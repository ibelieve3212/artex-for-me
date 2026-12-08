package server

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// resetKBCurator 把入库员的 seed 状态清回「未预置」：清 flag、删 agent。
// 只用于测试 —— 生产必须保留 flag，否则每次启动都会重跑 seed（虽幂等但白费）。
func resetKBCurator(t *testing.T, s *Server) {
	t.Helper()
	for _, k := range []string{"kb_curator_agent_seed_v1", "kb_curator_kbsearch_bind_v1", kbCuratorFiredSetting} {
		_ = s.m.pg.SetSetting(k, "")
	}
	for _, k := range []string{"kb_curator_agent_seed_v1", "kb_curator_kbsearch_bind_v1"} {
		if _, err := s.m.pg.Exec(`DELETE FROM settings WHERE key=$1`, k); err != nil {
			t.Fatalf("清 flag %s 失败: %v", k, err)
		}
	}
	if _, err := s.m.pg.Exec(`DELETE FROM agents WHERE key='kb_curator'`); err != nil {
		t.Fatalf("删 agent 失败: %v", err)
	}
	s.kbCuratorMu.Lock()
	s.kbCuratorFired = nil
	s.kbCuratorMu.Unlock()
}

// seedKBToolRows 把 kb_* 三行工具写进 tools 表。
//
// 生产里这步由 wireTools → BuiltinToolSeeds 完成（server.New 在 seedOrchestrationTools
// 之前调用），但 newCheckServer 直接开库、不走那段启动流程，所以测试要自己补。
// 这也正说明 AddAgentToToolBinding 的静默失败风险：工具行不存在时 UPDATE 命中 0 行，
// 绑定直接丢掉而没有任何报错。
func seedKBToolRows(t *testing.T, s *Server) {
	t.Helper()
	for _, key := range []string{"kb_search", "kb_get", "kb_add"} {
		var n int
		if err := s.m.pg.QueryRow(`SELECT count(*) FROM tools WHERE key=$1`, key).Scan(&n); err != nil {
			t.Fatalf("查工具行失败: %v", err)
		}
		if n > 0 {
			continue
		}
		if _, err := s.m.pg.Exec(`INSERT INTO tools(key, description, schema, agents, enabled, system)
VALUES ($1, 'test', '{}'::jsonb, '[]'::jsonb, true, true)`, key); err != nil {
			t.Fatalf("插入工具行 %s 失败: %v", key, err)
		}
	}
}

// agentBoundTo 查一个工具当前的 agents 数组里有没有该 agent。
// 没有 ToolAgentBound 这种现成方法，这里直接查库，避免为测试改生产代码。
func agentBoundTo(t *testing.T, s *Server, toolKey, agentKey string) bool {
	t.Helper()
	var raw string
	if err := s.m.pg.QueryRow(`SELECT COALESCE(agents::text,'[]') FROM tools WHERE key=$1`, toolKey).Scan(&raw); err != nil {
		t.Fatalf("查工具 %s 绑定失败: %v", toolKey, err)
	}
	return strings.Contains(raw, `"`+agentKey+`"`)
}

// 入库员只在「验证通过」后派发：误报和不确定都不该进知识库。
// 走的是 finishCheck 的真实路径（不绕过 verdict 判定）。
func TestMaybeDispatchKBCuratorOnlyOnVerified(t *testing.T) {
	s, fid := newCheckServer(t)
	ctx := context.Background()

	for _, tc := range []struct {
		verdict string
		want    bool
	}{
		{"false_positive", false},
		{"inconclusive", false},
		{"verified", true},
	} {
		c, conv, _, err := s.m.pg.CreateFindingCheck(ctx, fid, db.FindingCheckKindVerify)
		if err != nil {
			t.Fatalf("建 check 失败: %v", err)
		}
		if conv == nil || conv.ID == 0 {
			t.Fatal("check 没建出会话，RecordFindingCheckResult 无从归属")
		}
		if _, err := s.m.pg.StartFindingCheck(ctx, c.ID); err != nil {
			t.Fatalf("启动 check 失败: %v", err)
		}
		if err := s.m.pg.RecordFindingCheckResult(ctx, conv.ID, tc.verdict, "结论", "证据"); err != nil {
			t.Fatalf("写 verdict 失败: %v", err)
		}
		s.finishCheck(c.ID, "completed", "")

		got, _, err := s.m.pg.GetSetting(kbCuratorFiredSetting)
		if err != nil {
			t.Fatalf("读已派集合失败: %v", err)
		}
		fired := strings.Contains(","+got+",", ","+strconv.FormatInt(fid, 10)+",")
		if fired != tc.want {
			t.Fatalf("verdict=%s 派发=%v 期望 %v（已派集合=%q）", tc.verdict, fired, tc.want, got)
		}
		// 下一轮换个 finding 才能再测（同一 finding 只派一次），
		// 所以每轮清掉集合、换一个新 finding。
		_ = s.m.pg.SetSetting(kbCuratorFiredSetting, "")
		s.kbCuratorMu.Lock()
		s.kbCuratorFired = nil
		s.kbCuratorMu.Unlock()
		if tc.verdict != "verified" {
			continue
		}
	}
}

// 同一 finding 只派一次：重复验证不该把同一条 POC 反复塞进库。
func TestKBCuratorDedupByFinding(t *testing.T) {
	s, _ := newCheckServer(t)
	if !s.markKBCuratorFired(4242) {
		t.Fatal("首次派发应成功")
	}
	if s.markKBCuratorFired(4242) {
		t.Fatal("同一 finding 第二次不该再派")
	}
}

// 去重集合必须落库（跨重启）：内存清空后从 settings 读回来仍然记得。
func TestKBCuratorFiredPersists(t *testing.T) {
	s, _ := newCheckServer(t)
	s.markKBCuratorFired(777)

	// 模拟重启：清空进程内缓存，只留 settings。
	s.kbCuratorMu.Lock()
	s.kbCuratorFired = nil
	s.kbCuratorMu.Unlock()

	if s.markKBCuratorFired(777) {
		t.Fatal("重启后没有从 settings 恢复已派集合，会重复派发")
	}
}

// 入库员 agent 必须真的被 seed 出来，且绑到三个 kb 工具上。
func TestSeedKBCuratorAgent(t *testing.T) {
	s, _ := newCheckServer(t)
	seedKBToolRows(t, s)
	// 测试库跨用例、跨运行共享，flag / agent 可能已被上一轮写过。
	// 先清干净，才测得到「从零 seed」这条路径。
	resetKBCurator(t, s)
	s.seedKBCuratorAgent()

	a, err := s.m.pg.GetAgentByKey("kb_curator")
	if err != nil || a == nil {
		t.Fatalf("kb_curator agent 未 seed: %v", err)
	}
	for _, want := range []string{"kb_search", "kb_get", "kb_add"} {
		if !agentBoundTo(t, s, want, "kb_curator") {
			t.Fatalf("kb_curator 未绑定 %s（它只有这三个工具）", want)
		}
	}
}

// fixKBCuratorToolBinding 的用途：老库里 kb_search 那行的 agents 不含入库员，
// 必须补一次。这里模拟那行被改回去，再确认补绑真的生效。
func TestFixKBCuratorToolBinding(t *testing.T) {
	s, _ := newCheckServer(t)
	seedKBToolRows(t, s)
	resetKBCurator(t, s)
	s.seedKBCuratorAgent()

	// 模拟老库：把 kb_curator 从 kb_search 的 agents 里摘掉。
	if err := s.m.pg.RemoveAgentFromTool("kb_curator", "kb_search"); err != nil {
		t.Fatalf("摘除绑定失败: %v", err)
	}
	if agentBoundTo(t, s, "kb_search", "kb_curator") {
		t.Fatal("前置条件失败：应已摘除")
	}

	s.fixKBCuratorToolBinding()

	if !agentBoundTo(t, s, "kb_search", "kb_curator") {
		t.Fatal("补绑后 kb_search 仍未绑定给入库员")
	}
}
