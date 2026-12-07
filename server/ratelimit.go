package server

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// authFailSteps 是认证失败的退避阶梯：累计失败达到阈值即封禁一段时间。
// 量级取 5 次 30 秒 / 10 次 5 分钟 / 20 次 30 分钟 —— 既能挡住在线爆破，
// 又不会让手滑的用户等太久。
//
// 为什么需要它：auth.go 的三个入口（init / login / change-password）原本没有任何
// 失败计数。gate.go 里那套 ipRateLimiter 限的是「伪装门控口令」，认证端点根本不经过
// 它 —— 一旦服务监听在 0.0.0.0 或被反代到公网，登录接口就是可无限爆破的。
var authFailSteps = []struct {
	fails int
	wait  time.Duration
}{
	{5, 30 * time.Second},
	{10, 5 * time.Minute},
	{20, 30 * time.Minute},
}

// authLimiter 是按来源 IP 的内存版认证失败退避器。零值可用（recs 惰性初始化），
// 这样任何 `&Server{}` 构造的实例（含测试）都不必显式初始化。
type authLimiter struct {
	mu   sync.Mutex
	recs map[string]*authRec
}

type authRec struct {
	fails        int
	blockedUntil time.Time
	last         time.Time
}

// ensureLocked 惰性建表，调用方必须已持锁。
func (l *authLimiter) ensureLocked() {
	if l.recs == nil {
		l.recs = map[string]*authRec{}
	}
}

// blocked 报告该 IP 是否仍在封禁期内，以及还需等待多久。
func (l *authLimiter) blocked(ip string) (time.Duration, bool) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[ip]
	if !ok {
		return 0, false
	}
	if now.Before(r.blockedUntil) {
		return r.blockedUntil.Sub(now), true
	}
	return 0, false
}

// fail 记一次认证失败，并按阶梯刷新封禁截止时间。
func (l *authLimiter) fail(ip string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gcLocked(now)
	r, ok := l.recs[ip]
	if !ok {
		l.ensureLocked()
		r = &authRec{}
		l.recs[ip] = r
	}
	r.fails++
	r.last = now
	for _, s := range authFailSteps {
		if r.fails >= s.fails {
			r.blockedUntil = now.Add(s.wait)
		}
	}
}

// reset 在认证成功后清零该 IP 的失败记录。
func (l *authLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.recs, ip)
}

// gcLocked 惰性清理：记录多起来时把两小时没活动、且已过封禁期的条目丢掉，
// 避免长期运行时 map 无限增长。
func (l *authLimiter) gcLocked(now time.Time) {
	if len(l.recs) < 2048 {
		return
	}
	cutoff := now.Add(-2 * time.Hour)
	for ip, r := range l.recs {
		if r.last.Before(cutoff) && now.After(r.blockedUntil) {
			delete(l.recs, ip)
		}
	}
}

// statusRecorder 只抓状态码，其余行为完整透传给底层 ResponseWriter。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// rateLimitAuth 给认证类接口套上按 IP 的失败退避。
//
// 计分规则刻意只认 401：
//
//	· 200 / 204 → 成功，清零
//	· 401       → 认证失败，累加
//	· 400 格式错误、403 未初始化、503 数据源不可用 → 不计
//
// 这样一次数据库抖动（503）不会把正常用户锁在门外，也不会让攻击者靠发垃圾请求
// 就把别人（共享出口 IP 的同事）打进封禁。
func (s *Server) rateLimitAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIPForRateLimit(r)
		if wait, blocked := s.authLimit.blocked(ip); blocked {
			secs := int(wait.Seconds())
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests,
				fmt.Sprintf("尝试次数过多，请 %d 秒后再试", secs))
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		next(rec, r)
		switch rec.status {
		case http.StatusUnauthorized:
			s.authLimit.fail(ip)
		case http.StatusOK, http.StatusNoContent:
			s.authLimit.reset(ip)
		}
	}
}

// clientIPForRateLimit 返回用于限流的来源 IP。
//
// 直连时用 RemoteAddr；只有当对端本身是回环/内网地址（也就是我们自己的反向代理）
// 时才采信 X-Forwarded-For 的第一段。否则公网客户端随手伪造该头就能把限流打散、
// 每个请求换一个"IP"，限流形同虚设。
func clientIPForRateLimit(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
				return first
			}
		}
	}
	return host
}
