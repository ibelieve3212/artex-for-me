package agent

// 后台命令监管。
//
// 背景：Bash 前台命令超过 timeout 后，norma 不会 kill 进程，而是把它转后台
// （norma@v0.4.3/tool/bash.go:141），进程继续跑到自己结束。而全局命令闸门的
// 槽在工具返回的那一刻就归还了 —— 于是一个已经转后台的进程对并发限制完全不可见。
// 事故现场就是这样：150 个 worker 各自留下一条 find /，闸门显示 in_use 只有个位数，
// 宿主 IO 却被打满。
//
// 这一层在工具调用外面兜底，三个约束：
//
//  1. 生命期上限。显式 run_in_background 的给 30 分钟；前台超时转后台的给 10 分钟；
//     被判为全盘遍历的（与内置拦截规则同一组模式）只给 3 分钟。
//  2. 并发额度。每个会话最多 4 个后台任务，进程级最多 12 个；超出的直接终止。
//  3. 终止写日志，模型会收到任务结束通知（norma 在进程退出时统一发）。
//
// 为什么包装而不是改 norma：它是外部模块，同样的"超时转后台"语义别处也在用；
// 包装层只用公开 API（Tasks.List/Get/Kill），SDK 升级不会跟丢。静态拦截规则负责
// "不让它启动"，这一层负责"万一启动了也有上限"——比如命令写进脚本再执行就绕过了
// 文本规则，但绕不过生命期。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/db"
)

// bgPolicy 是监管策略。默认值为 4 核 3.9G 的机器实测取值；都可用环境变量覆盖。
type bgPolicy struct {
	maxPerSession int           // 每个会话（一个 Tasks Manager）同时存活的后台任务上限
	maxGlobal     int           // 进程级上限
	explicit      time.Duration // 显式 run_in_background 的生命期
	overrun       time.Duration // 前台超时转后台后的生命期
	heavy         time.Duration // 全盘遍历类命令的生命期
}

func defaultBGPolicy() bgPolicy {
	return bgPolicy{
		maxPerSession: envPositiveInt("ARTEX_BG_MAX_PER_SESSION", 4),
		maxGlobal:     envPositiveInt("ARTEX_BG_MAX_GLOBAL", 12),
		explicit:      envPositiveSeconds("ARTEX_BG_TASK_SECONDS", 30*time.Minute),
		overrun:       envPositiveSeconds("ARTEX_BG_OVERRUN_SECONDS", 10*time.Minute),
		heavy:         envPositiveSeconds("ARTEX_BG_HEAVY_SECONDS", 3*time.Minute),
	}
}

// lifetime 给出这条命令允许活多久。全盘遍历优先于"显式后台"——它更危险，
// 即使 agent 主动放后台也不能给长预算。
func (p bgPolicy) lifetime(cmd string, explicit bool) time.Duration {
	if db.LooksLikeWholeRootScan(cmd) {
		return p.heavy
	}
	if explicit {
		return p.explicit
	}
	return p.overrun
}

// admits 是额度判定（纯函数，便于单测）。
func (p bgPolicy) admits(global, perSession int) bool {
	return global < p.maxGlobal && perSession < p.maxPerSession
}

// bgKey 用「会话 Manager 指针 + 任务 ID」联合定位一条后台任务。
// 不同会话各自有独立的 actool.Manager，任务编号都从 task_1 开始；若只拿 id
// 当全局 map key，后来的会话会覆盖先前的条目，导致 total/perMgr 计数永久泄漏、
// 最终把整个进程的后台额度卡死在上限。
type bgKey struct {
	mgr *actool.Manager
	id  string
}

// bgEntry 是一条被监管的后台任务。
type bgEntry struct {
	mgr      *actool.Manager
	id       string
	cmd      string
	deadline time.Time
}

// bgSupervisor 是进程级单例。sweep 每 2 秒复查一次：任务结束了就释放额度，
// 超期了就 kill。
type bgSupervisor struct {
	policy  bgPolicy
	mu      sync.Mutex
	byKey   map[bgKey]*bgEntry
	perMgr  map[*actool.Manager]int
	total   int
	started bool
}

var bgSup = &bgSupervisor{
	policy: defaultBGPolicy(),
	byKey:  map[bgKey]*bgEntry{},
	perMgr: map[*actool.Manager]int{},
}

// adopt 登记一条后台任务。额度已满时返回 ok=false，由调用方负责 kill。
func (s *bgSupervisor) adopt(mgr *actool.Manager, id, cmd string, explicit bool) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 准入前先清理已结束的条目，避免刚结束的任务在 2s sweep 间隔内误占额度。
	s.reapTerminalLocked()
	key := bgKey{mgr: mgr, id: id}
	if existing, ok := s.byKey[key]; ok {
		return time.Until(existing.deadline), true
	}
	if !s.policy.admits(s.total, s.perMgr[mgr]) {
		return 0, false
	}
	life := s.policy.lifetime(cmd, explicit)
	s.byKey[key] = &bgEntry{mgr: mgr, id: id, cmd: cmd, deadline: time.Now().Add(life)}
	s.perMgr[mgr]++
	s.total++
	if !s.started {
		s.started = true
		go s.loop()
	}
	return life, true
}

func (s *bgSupervisor) dropLocked(key bgKey) {
	e, ok := s.byKey[key]
	if !ok {
		return
	}
	delete(s.byKey, key)
	if n := s.perMgr[e.mgr]; n <= 1 {
		delete(s.perMgr, e.mgr)
	} else {
		s.perMgr[e.mgr] = n - 1
	}
	if s.total > 0 {
		s.total--
	}
}

func (s *bgSupervisor) reapTerminalLocked() {
	for key, e := range s.byKey {
		info, ok := e.mgr.Get(e.id)
		if !ok || info.Status.Terminal() {
			s.dropLocked(key)
		}
	}
}

func (s *bgSupervisor) loop() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for range t.C {
		s.sweep()
	}
}

func (s *bgSupervisor) sweep() {
	var expired []*bgEntry
	now := time.Now()
	s.mu.Lock()
	for key, e := range s.byKey {
		info, ok := e.mgr.Get(e.id)
		if !ok || info.Status.Terminal() {
			s.dropLocked(key)
			continue
		}
		if now.After(e.deadline) {
			expired = append(expired, e)
			s.dropLocked(key) // 先释放额度，kill 放在锁外做
		}
	}
	s.mu.Unlock()
	for _, e := range expired {
		e.mgr.Kill(e.id)
		log.Printf("[bg] 终止超期后台任务 %s（命令：%s）", e.id, clipRunes(e.cmd, 120))
	}
}

// superviseBash 给 Bash 工具套一层后台监管。
func superviseBash(t actool.CoreTool) actool.CoreTool {
	if t == nil {
		return nil
	}
	return &supervisedBash{CoreTool: t}
}

type supervisedBash struct{ actool.CoreTool }

func (s *supervisedBash) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	// 没有任务管理器就没有后台能力，原样透传（单测和非交互场景都走这条）。
	if tc == nil || tc.Tasks == nil {
		return s.CoreTool.Call(ctx, in, tc)
	}
	var args struct {
		Command         string `json:"command"`
		RunInBackground bool   `json:"run_in_background"`
	}
	_ = json.Unmarshal(in, &args)

	before := make(map[string]bool, 8)
	for _, ti := range tc.Tasks.List() {
		before[ti.ID] = true
	}

	res, err := s.CoreTool.Call(ctx, in, tc)
	if err != nil {
		return res, err
	}

	for _, ti := range tc.Tasks.List() {
		if ti.Status != actool.TaskRunning || before[ti.ID] {
			continue
		}
		// 只认本次调用自己创建的任务：命令必须一字不差地对上。并行工具调用
		// 可能同时 spawn，靠这个把别人家的任务排除掉。
		if args.Command == "" || ti.Command != args.Command {
			continue
		}
		if _, ok := bgSup.adopt(tc.Tasks, ti.ID, ti.Command, args.RunInBackground); !ok {
			tc.Tasks.Kill(ti.ID)
			log.Printf("[bg] 拒绝后台任务 %s：额度已满（%s）", ti.ID, clipRunes(ti.Command, 120))
			return actool.Errorf(fmt.Sprintf(
				"后台任务已达上限（每会话 %d 个 / 进程级 %d 个），本条命令已被平台终止。"+
					"请先用 TaskStop 收掉不再需要的后台任务，或改成前台执行。",
				bgSup.policy.maxPerSession, bgSup.policy.maxGlobal)), nil
		}
	}
	return res, nil
}

// ── 小工具 ─────────────────────────────────────────────────────────────────

func envPositiveInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func envPositiveSeconds(key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return def
}

// clipRunes 按字符截断，避免把一个 UTF-8 字符劈成两半。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
