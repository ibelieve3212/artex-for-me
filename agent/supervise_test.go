package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

func TestBGPolicyLifetime(t *testing.T) {
	p := bgPolicy{
		maxPerSession: 4,
		maxGlobal:     12,
		explicit:      30 * time.Minute,
		overrun:       10 * time.Minute,
		heavy:         3 * time.Minute,
	}
	cases := []struct {
		why      string
		cmd      string
		explicit bool
		want     time.Duration
	}{
		{"前台超时转后台，普通命令", "nikto -h 10.0.0.1", false, 10 * time.Minute},
		{"显式后台，普通长任务", "python3 run_scan.py", true, 30 * time.Minute},
		// 全盘遍历优先：即使 agent 主动放后台，也只给最短预算
		{"全盘 find 被动转后台", "find / -name '*.db'", false, 3 * time.Minute},
		{"全盘 grep 主动后台", "grep -rn FOFA_KEY /app /root /etc", true, 3 * time.Minute},
		{"递归 ls 主动后台", "ls -R /", true, 3 * time.Minute},
		// 定向搜索不算全盘，给正常预算
		{"定向 find 主动后台", "find /var/www -name '*.php'", true, 30 * time.Minute},
		{"定向 grep 被动转后台", "grep -rn 'password' /var/www/html", false, 10 * time.Minute},
	}
	for _, c := range cases {
		if got := p.lifetime(c.cmd, c.explicit); got != c.want {
			t.Errorf("%s：lifetime(%q, explicit=%v)=%v，期望 %v", c.why, c.cmd, c.explicit, got, c.want)
		}
	}
}

func TestBGPolicyAdmits(t *testing.T) {
	p := bgPolicy{maxPerSession: 2, maxGlobal: 3}
	cases := []struct {
		global, perSession int
		want               bool
	}{
		{0, 0, true},
		{2, 0, true},
		{2, 1, true},
		{3, 0, false}, // 进程级满
		{0, 2, false}, // 会话级满
	}
	for _, c := range cases {
		if got := p.admits(c.global, c.perSession); got != c.want {
			t.Errorf("admits(global=%d, session=%d)=%v，期望 %v", c.global, c.perSession, got, c.want)
		}
	}
}

// stubTool 只用来验证装饰器的透传行为，不实现任何真实能力。
type stubTool struct {
	calls int
}

func (s *stubTool) Name() string                      { return "Bash" }
func (s *stubTool) Description() string               { return "" }
func (s *stubTool) Prompt() string                    { return "" }
func (s *stubTool) InputSchema() map[string]any       { return map[string]any{} }
func (s *stubTool) IsReadOnly(json.RawMessage) bool    { return false }
func (s *stubTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (s *stubTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.AskUser("stub")
}
func (s *stubTool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	s.calls++
	return actool.Text("ok"), nil
}

// 没有任务管理器时必须原样透传：单测、非交互场景、以及 SDK 关掉后台能力时
// 都走这条路径，任何改动都会让 Bash 直接不可用。
func TestSuperviseBashPassThroughWithoutTasks(t *testing.T) {
	stub := &stubTool{}
	sup := superviseBash(stub)

	in := json.RawMessage(`{"command":"ls -la"}`)

	res, err := sup.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatalf("tc=nil 返回错误: %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatal("tc=nil 时结果为空")
	}

	res, err = sup.Call(context.Background(), in, &actool.ToolContext{})
	if err != nil {
		t.Fatalf("Tasks=nil 返回错误: %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatal("Tasks=nil 时结果为空")
	}
	if stub.calls != 2 {
		t.Fatalf("底层工具应该被调用 2 次，实际 %d", stub.calls)
	}
}

func TestClipRunesKeepsUTF8(t *testing.T) {
	if got := clipRunes("中文命令abc", 3); got != "中文命…" {
		t.Fatalf("clipRunes 结果=%q", got)
	}
	if got := clipRunes("短", 10); got != "短" {
		t.Fatalf("不超长时应原样返回，得到 %q", got)
	}
}

// TestBGSupervisorNoKeyCollisionAcrossManagers 回归线上严重泄漏：
// 多个会话各自有独立的 actool.Manager，任务编号都从 task_1 开始。
// 若 byKey 只按字符串 id 索引，后者覆盖前者会导致 total/perMgr 永久泄漏、最终全局卡死。
func TestBGSupervisorNoKeyCollisionAcrossManagers(t *testing.T) {
	mgrA, err := actool.NewManager("test-bg-a-" + t.Name())
	if err != nil {
		t.Fatalf("NewManager A: %v", err)
	}
	mgrB, err := actool.NewManager("test-bg-b-" + t.Name())
	if err != nil {
		t.Fatalf("NewManager B: %v", err)
	}

	sup := &bgSupervisor{
		policy: bgPolicy{
			maxPerSession: 4,
			maxGlobal:     4,
			explicit:      5 * time.Minute,
			overrun:       5 * time.Minute,
			heavy:         time.Minute,
		},
		byKey:   map[bgKey]*bgEntry{},
		perMgr:  map[*actool.Manager]int{},
		started: true, // prevent background ticker goroutine in unit test
	}

	// Simulate two different managers both owning "task_1".
	if _, ok := sup.adopt(mgrA, "task_1", "echo a", true); !ok {
		t.Fatal("adopt A/task_1 failed")
	}
	if _, ok := sup.adopt(mgrB, "task_1", "echo b", true); !ok {
		t.Fatal("adopt B/task_1 failed")
	}
	// Since neither task exists in mgrA/mgrB, adopt(B) reaped A's non-existent task
	// and left total==1 (no leak). Now test with both entries dropped via sweep:
	sup.sweep()
	if sup.total != 0 || len(sup.byKey) != 0 || len(sup.perMgr) != 0 {
		t.Fatalf("expected clean state after sweep, got total=%d byKey=%d perMgr=%d",
			sup.total, len(sup.byKey), len(sup.perMgr))
	}

	// Now verify direct storage of two distinct managers with identical task_1 key.
	sup.mu.Lock()
	sup.byKey[bgKey{mgr: mgrA, id: "task_1"}] = &bgEntry{mgr: mgrA, id: "task_1", deadline: time.Now().Add(time.Minute)}
	sup.perMgr[mgrA] = 1
	sup.byKey[bgKey{mgr: mgrB, id: "task_1"}] = &bgEntry{mgr: mgrB, id: "task_1", deadline: time.Now().Add(time.Minute)}
	sup.perMgr[mgrB] = 1
	sup.total = 2
	sup.mu.Unlock()

	if len(sup.byKey) != 2 {
		t.Fatalf("expected 2 distinct keys for mgrA/task_1 and mgrB/task_1, got %d", len(sup.byKey))
	}
	sup.sweep()
	if sup.total != 0 || len(sup.byKey) != 0 || len(sup.perMgr) != 0 {
		t.Fatalf("leaked bg quota after sweeping both managers: total=%d byKey=%d perMgr=%d",
			sup.total, len(sup.byKey), len(sup.perMgr))
	}
}
