package guard

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrQueueFull 表示全局命令并发槽满、且排队人数已达上限。
// 调用方据此给出「排队已满，稍后重试」而不是让 agent 干等。
var ErrQueueFull = errors.New("命令排队已满")

// maxLease 是单个执行槽的最长占用时间。超过它还没释放的槽视为泄漏并强制回收。
//
// 为什么需要兜底：槽在 PreToolUse 里拿、在 PostToolUse 里还。只要有一条工具
// 调用没有走到 PostToolUse（进程 panic、上层把 hook 链截断、SDK 行为变化），
// 槽就永远回不来 —— 表现为「所有 worker 全部卡在排队」，比不限制还糟。定时
// 回收让最坏情况从「永久卡死」降级成「一个长命令被重复计数」。
const maxLease = 45 * time.Minute

// Policy 是跨 agent 的全局命令闸门。
//
// 为什么是全局而不是每任务：worker 数 × 每 worker 的并发 × 每命令的子进程，
// 真实并发是相乘的。任务级上限管不住「10 个任务各 50 条命令」这种叠加 ——
// 4 核 3.9G 的机器就是被这样打死的（负载飙到 200+，SSH 都上不去）。
//
// 1000+ workers 调度设计：
//   - 使用侵入式 FIFO 双向链表 + sync.Pool 复用 waiter 通道 + 直接槽位交接（direct handoff）：
//     Release() 直接把槽位过户给队首 waiter 并精准唤醒 1 个等待者，被唤醒者无需二次加锁，
//     彻底消除 1000-worker 惊群、超发唤醒与长跑队列切片反复扩容；中途 ctx 取消也是 O(1)。
//   - leases 使用环形缓冲队列，持续满载运行不反复扩容拷贝。
//   - 支持运行期弹性调低有效并发上限（pressureCap）：当检测到系统高负载（CPU/内存压力）时，
//     只收紧新槽放行速度、平稳排队而不是把宿主机打死。
type Policy struct {
	mu          sync.Mutex
	waitHead    *policyWaiter // FIFO 队首
	waitTail    *policyWaiter // FIFO 队尾
	max         int           // 配置并发上限，<=0 表示不限制
	pressureCap int           // 运行期压力自适应上限（0 = 不生效，>0 时取 min(max, pressureCap)）
	queueCap    int           // <=0 表示排队不设上限
	inUse       int
	waiting     int
	leases      []time.Time // 环形缓冲：每个占用槽的开始时间
	leaseHead   int
	leaseLen    int
	brute       bool
	// stats 用于说明闸门到底起没起作用（/api/settings 回显、排查用）
	acquiredTotal uint64
	queuedTotal   uint64
	rejectedTotal uint64
	reclaimed     uint64
	peak          int
}

type policyWaiter struct {
	ch      chan struct{} // cap=1，由 sync.Pool 复用
	prev    *policyWaiter
	next    *policyWaiter
	queued  bool // 是否仍在 waitHead..waitTail 链表中
	granted bool // 是否已由 wakeEligibleLocked 直接过户槽位
}

var policyWaiterPool = sync.Pool{
	New: func() any {
		return &policyWaiter{ch: make(chan struct{}, 1)}
	},
}

func getPolicyWaiter() *policyWaiter {
	w := policyWaiterPool.Get().(*policyWaiter)
	w.prev = nil
	w.next = nil
	w.queued = false
	w.granted = false
	return w
}

func putPolicyWaiter(w *policyWaiter) {
	w.prev = nil
	w.next = nil
	w.queued = false
	w.granted = false
	policyWaiterPool.Put(w)
}

// NewPolicy 按生效配置建闸门。max/queueCap 由调用方从 config.Runtime 传进来。
func NewPolicy(max, queueCap int, bruteBlock bool) *Policy {
	return &Policy{
		max:      max,
		queueCap: queueCap,
		brute:    bruteBlock,
	}
}

// effectiveMaxLocked 返回当前实际生效的并发上限（融合配置上限与系统压力自适应上限）。
func (p *Policy) effectiveMaxLocked() int {
	if p.max <= 0 {
		return p.pressureCap // max=0 表示用户未设限；若无压力返回 0（不限），有压力则按压力上限兜底
	}
	if p.pressureCap > 0 && p.pressureCap < p.max {
		return p.pressureCap
	}
	return p.max
}

// SetMax 在运行期调整并发上限（改配置/改设置后调用）。0 或负数 = 不限。
func (p *Policy) SetMax(n int) {
	p.mu.Lock()
	p.max = n
	p.wakeEligibleLocked()
	p.mu.Unlock()
}

// SetPressureCap 设置系统压力自适应并发上限（0 = 解除压力限制，恢复配置值）。
// 供后台资源采样器在高 CPU/内存时动态节流，防止 1000+ worker 同时拉起子进程把机器拖死。
func (p *Policy) SetPressureCap(n int) {
	if n < 0 {
		n = 0
	}
	p.mu.Lock()
	if p.pressureCap == n {
		p.mu.Unlock()
		return
	}
	p.pressureCap = n
	p.wakeEligibleLocked()
	p.mu.Unlock()
}

// SetQueueCap 在运行期调整排队上限。0 = 不限。
func (p *Policy) SetQueueCap(n int) {
	p.mu.Lock()
	p.queueCap = n
	p.wakeEligibleLocked()
	p.mu.Unlock()
}

// SetBruteForceBlock 在运行期开关爆破拦截。
func (p *Policy) SetBruteForceBlock(on bool) {
	p.mu.Lock()
	p.brute = on
	p.mu.Unlock()
}

// BruteForceBlockEnabled 返回当前是否拦截爆破。
func (p *Policy) BruteForceBlockEnabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.brute
}

// Acquire 申请一个执行槽，拿不到就进入 FIFO 队列阻塞排队；ctx 取消或排队已满时返回错误。
//
// 1000+ workers 并发下使用侵入式双向链表 + 槽位直接交接（direct handoff）：
// Release() 直接把槽位过户给队首 1 个等待者，被唤醒者无需再次抢锁，
// 入队/出队/取消全部 O(1) 且稳态零堆分配。
func (p *Policy) Acquire(ctx context.Context) error {
	p.mu.Lock()
	p.reclaimLocked()
	effMax := p.effectiveMaxLocked()
	if effMax <= 0 {
		p.mu.Unlock()
		return nil
	}
	if p.inUse < effMax && p.waitHead == nil {
		p.inUse++
		p.pushLeaseLocked(time.Now())
		p.acquiredTotal++
		if p.inUse > p.peak {
			p.peak = p.inUse
		}
		p.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	if p.queueCap > 0 && p.waiting >= p.queueCap {
		p.rejectedTotal++
		p.mu.Unlock()
		return ErrQueueFull
	}

	// 进入 FIFO 等待链表，只等待属于自己的复用通道。
	w := getPolicyWaiter()
	p.pushWaiterLocked(w)
	p.queuedTotal++
	p.mu.Unlock()

	select {
	case <-w.ch:
		// 槽位已在 wakeEligibleLocked 中直接过户（或已切为不限流），无需二次加锁。
		putPolicyWaiter(w)
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.queued {
			p.unlinkWaiterLocked(w)
		} else {
			// 在 cancel 同时已被 wakeEligibleLocked 移出并发送了唤醒信号：排干通道并归还已过户的槽位。
			select {
			case <-w.ch:
			default:
			}
			if w.granted {
				if p.inUse > 0 {
					p.inUse--
				}
				if p.acquiredTotal > 0 {
					p.acquiredTotal--
				}
				p.popNewestLeaseLocked()
				p.wakeEligibleLocked()
			}
		}
		p.mu.Unlock()
		putPolicyWaiter(w)
		return ctx.Err()
	}
}

// Release 归还执行槽。必须与成功的 Acquire 一一对应。
func (p *Policy) Release() {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
	}
	p.popOldestLeaseLocked()
	p.wakeEligibleLocked()
	p.mu.Unlock()
}

// reclaimLocked 回收超时未释放的槽（防 hook 链断导致永久卡死）。
func (p *Policy) reclaimLocked() {
	if p.leaseLen == 0 {
		return
	}
	cut := time.Now().Add(-maxLease)
	n := len(p.leases)
	drop := 0
	for drop < p.leaseLen && p.leases[(p.leaseHead+drop)%n].Before(cut) {
		drop++
	}
	if drop == 0 {
		return
	}
	p.leaseHead = (p.leaseHead + drop) % n
	p.leaseLen -= drop
	if p.leaseLen == 0 {
		p.leaseHead = 0
	}
	p.inUse -= drop
	if p.inUse < 0 {
		p.inUse = 0
	}
	p.reclaimed += uint64(drop)
	p.wakeEligibleLocked()
}

// wakeEligibleLocked 按当前可用槽位数直接过户并唤醒对应数量的队首 waiter。
// 若有效上限为不限（<=0），一次性唤醒全部排队者。
func (p *Policy) wakeEligibleLocked() {
	if p.waitHead == nil {
		return
	}
	effMax := p.effectiveMaxLocked()
	if effMax <= 0 {
		for p.waitHead != nil {
			w := p.waitHead
			p.unlinkWaiterLocked(w)
			w.granted = false
			w.ch <- struct{}{}
		}
		return
	}
	if p.inUse >= effMax {
		return
	}
	now := time.Now()
	for p.waitHead != nil && p.inUse < effMax {
		w := p.waitHead
		p.unlinkWaiterLocked(w)
		p.inUse++
		p.pushLeaseLocked(now)
		p.acquiredTotal++
		if p.inUse > p.peak {
			p.peak = p.inUse
		}
		w.granted = true
		w.ch <- struct{}{}
	}
}

func (p *Policy) pushWaiterLocked(w *policyWaiter) {
	w.prev = p.waitTail
	w.next = nil
	w.queued = true
	if p.waitTail != nil {
		p.waitTail.next = w
	} else {
		p.waitHead = w
	}
	p.waitTail = w
	p.waiting++
}

func (p *Policy) unlinkWaiterLocked(w *policyWaiter) {
	if !w.queued {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		p.waitHead = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		p.waitTail = w.prev
	}
	w.prev = nil
	w.next = nil
	w.queued = false
	if p.waiting > 0 {
		p.waiting--
	}
}

func (p *Policy) pushLeaseLocked(t time.Time) {
	if p.leaseLen == len(p.leases) {
		newCap := len(p.leases) * 2
		if newCap < 32 {
			newCap = 32
		}
		next := make([]time.Time, newCap)
		if p.leaseLen > 0 {
			n := copy(next, p.leases[p.leaseHead:])
			copy(next[n:], p.leases[:p.leaseHead])
		}
		p.leases = next
		p.leaseHead = 0
	}
	idx := (p.leaseHead + p.leaseLen) % len(p.leases)
	p.leases[idx] = t
	p.leaseLen++
}

func (p *Policy) popOldestLeaseLocked() {
	if p.leaseLen == 0 {
		return
	}
	p.leaseHead++
	if p.leaseHead == len(p.leases) {
		p.leaseHead = 0
	}
	p.leaseLen--
	if p.leaseLen == 0 {
		p.leaseHead = 0
		if len(p.leases) > 256 {
			p.leases = nil
		}
	}
}

func (p *Policy) popNewestLeaseLocked() {
	if p.leaseLen == 0 {
		return
	}
	p.leaseLen--
	if p.leaseLen == 0 {
		p.leaseHead = 0
		if len(p.leases) > 256 {
			p.leases = nil
		}
	}
}

// Stats 返回闸门的可观测状态。
type Stats struct {
	Max          int    `json:"max"`
	EffectiveMax int    `json:"effective_max"`
	PressureCap  int    `json:"pressure_cap,omitempty"`
	InUse        int    `json:"in_use"`
	Waiting      int    `json:"waiting"`
	QueueCap     int    `json:"queue_cap"`
	Peak         int    `json:"peak"`
	Acquired     uint64 `json:"acquired_total"`
	Queued       uint64 `json:"queued_total"`
	Rejected     uint64 `json:"rejected_total"`
	Reclaimed    uint64 `json:"reclaimed_total"`
}

// Stats 返回当前闸门状态快照。
func (p *Policy) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Stats{
		Max: p.max, EffectiveMax: p.effectiveMaxLocked(), PressureCap: p.pressureCap,
		InUse: p.inUse, Waiting: p.waiting, QueueCap: p.queueCap,
		Peak: p.peak, Acquired: p.acquiredTotal, Queued: p.queuedTotal,
		Rejected: p.rejectedTotal, Reclaimed: p.reclaimed,
	}
}

// ---------- 暴力破解识别 ----------

// bruteToolRe 命中常见的爆破/喷洒工具。刻意只匹配「命令单词」，不匹配参数值，
// 否则一条注释里出现 hydra 也会被拦。
var bruteToolRe = regexp.MustCompile(`(?i)(^|[\s;&|()\x60])(hydra|medusa|ncrack|patator|crowbar|brutex|bruter|onesixtyone|enum4linux|kerbrute|spray|ffuf|gobuster|dirb|dirsearch|feroxbuster|wfuzz|sublist3r|dnsrecon)([\s;&|()\x60]|$)`)

// passFileRe 命中「用字典文件喂口令/目录」的形态：-P passwords.txt、-w list.txt、
// --wordlist=...。字典多大看不了（运行期才存在），所以按「大规模工具 + 字典」
// 判定，不看行数。
var passFileRe = regexp.MustCompile(`(?i)(\s-\s?[PwW]\s|\s--wordlist[= ]|\s--passwords?[= ]|\s--users?[= ])\s*[^\s;|&]+`)

// loopBoundRe 只负责「循环上限」：{1..10000} 或 seq 1 10000。
//
// 刻意与下面的 loopBodyRe 分开：正则的交替是**最左匹配**而不是按分支顺序 ——
// 把它们写在一条里时，`for i in $(seq 1 10000)` 会先命中「循环体」那条分支
// （位置 0 更靠左），上限永远读不出来，10000 次的爆破会被判成 0 次放行。
var loopBoundRe = regexp.MustCompile(`\{(\d+)\.\.(\d+)\}|seq\s+(\d+)\s+(\d+)`)

// loopBodyRe 命中「for/while + do/read」的循环体（不含上限信息）。
var loopBodyRe = regexp.MustCompile(`(?i)\b(for|while)\b[^;|&]*\b(do|read)\b`)

// dictFileRe 命中「拿一个字典文件喂循环」：< pass.txt、-w list.txt、wordlist。
var dictFileRe = regexp.MustCompile(`(?i)(<\s*\S+|\s-[wPWp]\s*\S+|--wordlist[= ]\S+)`)

// bigNumRe 用于从命令里捞「可能的尝试次数」上限。
var bigNumRe = regexp.MustCompile(`\d+`)

// ClassifyBruteForce 判定一条命令是否属于暴力破解。
//
// 返回 (blocked, reason)。少量样本（尝试次数 ≤ config.BruteSampleAllow）放行：
// 验证一个凭据是否有效本来就要试几次，把它算成爆破会让 agent 连正常的
// 单口令验证都做不了。
func ClassifyBruteForce(cmd string, allowSamples int) (bool, string) {
	if strings.TrimSpace(cmd) == "" {
		return false, ""
	}
	if allowSamples <= 0 {
		allowSamples = 5
	}

	// 1) 本地循环类：先看循环上限，小于阈值算少量样本
	if m := loopBoundRe.FindStringSubmatch(cmd); m != nil {
		hi := loopUpperBound(m)
		if hi > 0 && hi <= allowSamples {
			return false, ""
		}
		if hi > allowSamples {
			return true, "本地循环尝试（上限 " + strconv.Itoa(hi) + " 次）属于暴力破解"
		}
	}
	// 2) 循环体 + 字典文件：while read p; do curl ...; done < pass.txt
	if loopBodyRe.MatchString(cmd) && dictFileRe.MatchString(cmd) {
		// 上限已经在上一步判过（少量样本直接放行），这里只剩「看不出上限」的形态，
		// 但只要有字典文件喂入，就是按字典规模在跑。
		return true, "循环读取字典文件逐条尝试"
	}

	// 3) 爆破工具：带字典/凭据参数才算，不带参数的 --help 之类放行
	if bruteToolRe.MatchString(cmd) {
		if passFileRe.MatchString(cmd) {
			return true, "使用爆破工具配合字典文件（" + firstMatch(bruteToolRe, cmd) + "）"
		}
		// 工具名命中但没有任何字典/凭据参数：可能是 --help 或单目标浅测，放行
		if strings.Contains(strings.ToLower(cmd), "--help") || strings.Contains(cmd, " -h") {
			return false, ""
		}
		if hasCredentialArgs(cmd) {
			return true, "使用爆破工具尝试口令（" + firstMatch(bruteToolRe, cmd) + "）"
		}
		return false, ""
	}

	// 4) xargs 灌字典：xargs -n1 -a pass.txt curl
	if passFileRe.MatchString(cmd) && strings.Contains(strings.ToLower(cmd), "xargs") {
		return true, "用 xargs 灌字典逐条尝试"
	}
	return false, ""
}

// loopUpperBound 从循环匹配里取上限值，取不到返回 0。
func loopUpperBound(m []string) int {
	// {1..1000} → m[1], m[2]；seq 1 1000 → m[3], m[4]
	pairs := [][2]string{
		{m[1], m[2]},
		{m[3], m[4]},
	}
	for _, p := range pairs {
		if p[0] == "" || p[1] == "" {
			continue
		}
		lo, err1 := strconv.Atoi(p[0])
		hi, err2 := strconv.Atoi(p[1])
		if err1 != nil || err2 != nil {
			continue
		}
		if hi >= lo {
			return hi - lo + 1
		}
		return lo - hi + 1
	}
	return 0
}

// hasCredentialArgs 判断是否给了口令/用户列表一类参数。
func hasCredentialArgs(cmd string) bool {
	l := strings.ToLower(cmd)
	for _, k := range []string{" -p ", " -p=", " -l ", " --pass", " --user", " -u ", "-t 4", "--threads"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

func firstMatch(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) > 2 {
		return strings.TrimSpace(m[2])
	}
	return "爆破工具"
}
