package server

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 上游网络波动（连接被重置、5xx、超时）不该让一整轮对话作废。
//
// 分层重试已经有一层：provider 内部对 5xx/429 有短暂的 backoff 重试。但那只覆盖
// 秒级的抖动。真遇到上游抽风几十秒（网关换节点、模型 overloaded），provider 那层
// 用完就放弃了 —— 到这里就是「这一轮直接失败，用户在界面上看到一条红色报错，
// 之后再无下文」。用户的原话是「直接被终止了，且后续没有任何恢复」。
//
// 这里补的是轮次级的那一层：认出「这是网络/上游的问题，不是这条活本身有问题」，
// 隔几秒重试，最多两次。判据必须严 —— 把 401 / 参数错 / 上下文超限也拿去重试，
// 只会白等 25 秒再给用户同样的报错。
const chatTransientRetries = 2

// chatRetryBackoff 是每次重试前的等待。变量而非常量：测试要把它压到毫秒。
var chatRetryBackoff = []time.Duration{5 * time.Second, 20 * time.Second}

// isTransientChatErr 判断这个错误值不值得重试。
//
// 只认传输层/上游可用性的症状。刻意**不**认：401/403（密钥错）、400（参数错）、
// 413（太长）、context canceled（用户停的，不是故障）。
func isTransientChatErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, bad := range []string{
		"context canceled", "context deadline exceeded", // 用户主动停 / 自己的预算到点
		"401", "403", "400", "413", "invalid api key", "unauthorized", "permission denied",
	} {
		if strings.Contains(s, bad) {
			return false
		}
	}
	for _, good := range []string{
		"timeout", "timed out", "i/o timeout",
		"connection reset", "connection refused", "connection abort",
		"broken pipe", "unexpected eof", "unexpected end", "eof",
		"temporarily unavailable", "temporary failure", "try again",
		"no such host", "dns", "tls handshake", "bad gateway", "service unavailable",
		"gateway time", "overloaded", "rate limit", "too many requests", "429",
		"status 500", "status 502", "status 503", "status 504", "status 529",
	} {
		if strings.Contains(s, good) {
			return true
		}
	}
	return false
}

// chatWithRetry 跑一轮对话，碰上传输层抖动就隔一会再来。
//
// 两个必须守住的边界：
//   - 总时长算在一起。每次重试都把 agentRunSeconds 的剩余额度传给 Chat，
//     否则「重试 2 次」等于把用户设的时长上限翻三倍。
//   - 每次重试都在时间里留一条活动。用户得看见「正在自动重试」，
//     而不是界面卡住半分钟毫无动静。
func (s *Server) chatWithRetry(ctx context.Context, ca *agent.ChatAgent, agentKey, sessionID, msg string,
	maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) error {
	return s.runWithTransientRetryE(ctx, agentKey, maxDuration, emit,
		func(ctx context.Context, budget time.Duration, emitNow func(db.Activity)) error {
			_, err := ca.Chat(ctx, agentKey, sessionID, msg, maxTurns, budget, webSearch, emitNow)
			return err
		})
}

// runWithTransientRetry 是重试骨架本身，把「跑一次」抽成回调 —— 这样不用造
// ChatAgent 也能测清楚「重试几次、什么时候不重试、预算怎么算」。
//
// runWithEmit 与 run 的区别只在 emit：它拿到的是「扣住终态」的那个 emit。
func (s *Server) runWithTransientRetry(ctx context.Context, agentKey string, maxDuration time.Duration,
	emit func(db.Activity), run func(context.Context, time.Duration) error) error {
	return s.runWithTransientRetryE(ctx, agentKey, maxDuration, emit,
		func(ctx context.Context, budget time.Duration, _ func(db.Activity)) error {
			return run(ctx, budget)
		})
}

// runWithTransientRetryE 是真正干活的版本：把「扣住终态的 emit」交给调用方，
// 调用方用它去跑一次（ChatAgent.Chat 的 emit 参数）。
func (s *Server) runWithTransientRetryE(ctx context.Context, agentKey string, maxDuration time.Duration,
	emit func(db.Activity), run func(context.Context, time.Duration, func(db.Activity)) error) error {

	started := time.Now()
	deadline := started.Add(maxDuration)

	remaining := func() time.Duration { return time.Until(deadline) }

	// 每次尝试的「终态」活动先扣在手里。
	//
	// 为什么必须扣：agent.Chat 在模型调用失败时会自己落一条 result 终态
	// （「终态 model_error：…重试用尽后意图标记为 blocked」）。那一层不知道
	// 我们还要重试 —— 直接落库的话，同一个会话里会先出现「已失败/已阻断」，
	// 紧接着出现「已完成」，两个互相矛盾的终态并排摆着，界面和任何读终态的
	// 消费者都会看糊涂。要重试就把这次尝试的终态作废；真的放弃时才补上。
	var held []db.Activity
	emitHold := func(a db.Activity) {
		if a.Kind == "result" {
			held = append(held, a)
			return
		}
		emit(a)
	}
	flushHeld := func() {
		for _, a := range held {
			emit(a)
		}
		held = nil
	}

	var err error
	for attempt := 0; ; attempt++ {
		left := remaining()
		// 剩余时间不够再看一眼就别开新的重试：开了也是注定超时。
		if left < 10*time.Second {
			if attempt > 0 {
				emit(db.Activity{Worker: agentKey, Kind: "text", IsError: true,
					Summary: "（重试中止：本次运行的时间预算已用完）",
					Detail:  "本次运行的时间预算已用完，停止自动重试。"})
			}
			if err == nil {
				err = context.DeadlineExceeded
			}
			flushHeld()
			return err
		}

		err = run(ctx, left, emitHold)
		if err == nil {
			flushHeld()
			return nil
		}
		if ctx.Err() != nil {
			// 用户手动停 / 服务关闭：不是故障，不该重试。
			flushHeld()
			return err
		}
		if attempt >= chatTransientRetries || !isTransientChatErr(err) {
			flushHeld()
			return err
		}

		wait := chatRetryBackoff[min(attempt, len(chatRetryBackoff)-1)]
		if wait >= remaining() {
			flushHeld()
			return err
		}
		// 这次尝试要作废了：它的终态不能落库。
		held = nil
		log.Printf("[conv] 上游抖动，%s 后自动重试（%d/%d）: %v",
			wait, attempt+1, chatTransientRetries, err)
		emit(db.Activity{Worker: agentKey, Kind: "text", IsError: true,
			Summary: "（上游网络波动，正在自动重试）",
			Detail: "上游网络波动：" + err.Error() +
				"\n正在自动重试（第 " + itoa(attempt+1) + " / " + itoa(chatTransientRetries) + " 次）——" +
				"已产出的内容不会丢，重试会接着上文继续。"})

		select {
		case <-ctx.Done():
			flushHeld()
			return err
		case <-time.After(wait):
		}
	}
}

// itoa 避免为一个简单拼串引入 strconv 到热路径（也保持本文件依赖面最小）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
