package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// 反证验证管线的服务端接线：
//  1. 手动/自动两个入口都落到同一套 finding_checks 状态机；
//  2. get_finding_check_context 必须把 chainskel 的反证清单真的交到模型手里
//     —— 清单是这条管线的判定质量所在，接不上等于白搬；
//  3. verified 结论经会话写回 findings.status，且原证据不被改动。

func newCheckServer(t *testing.T) (*Server, int64) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: td, tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	if err := s.seedFindingVerifier(); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(0, 0, "sql-injection", "验证测试", "high", "summary", "original proof 1 and 1=1", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	oldAugment, oldResolve, oldPrompt := agent.ToolAugment, agent.ToolResolve, agent.PromptOverride
	agent.ToolAugment = func(context.Context, string) ([]actool.CoreTool, agent.DeferredInfo, func()) {
		return s.findingCheckTools(), agent.DeferredInfo{}, func() {}
	}
	agent.ToolResolve = nil
	agent.PromptOverride = func(string) (string, bool) { return agent.VerifierDefaultPrompt, true }
	t.Cleanup(func() {
		cancel()
		waitRetestIdle(t, s)
		agent.ToolAugment, agent.ToolResolve, agent.PromptOverride = oldAugment, oldResolve, oldPrompt
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN (SELECT conversation_id FROM finding_checks WHERE finding_id=$1)`, fid)
		_, _ = pg.Exec(`DELETE FROM finding_checks WHERE finding_id=$1`, fid)
		_, _ = pg.DeleteFinding(fid)
		pg.Close()
	})
	return s, fid
}

func TestFindingVerifyThroughConversation(t *testing.T) {
	s, fid := newCheckServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return llm.Message{}, "", llm.Usage{}, ctx.Err()
			}
		}
		name, input := "get_finding_check_context", `{}`
		if n == 2 {
			// 上一轮的 tool_result 在这轮的 messages 里：清单一进模型就查得到。
			serialized, _ := json.Marshal(req.Messages)
			for _, want := range []string{
				"original proof 1 and 1=1", // 快照里的原证据
				"verifier_checklist",       // 清单字段
				"反证判定 checklist",           // 通用判据抬头
				"专项判据",                     // vulnclass 命中 → 专项判据
			} {
				if !bytes.Contains(serialized, []byte(want)) {
					t.Errorf("模型未收到 %q", want)
				}
			}
			name, input = "record_finding_check_result",
				`{"verdict":"verified","summary":"重放确认可复现","evidence":"两次请求响应长度稳定差 42 字节，对照请求无差异。"}`
		}
		if n > 2 {
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("结论已保存")}}, "end_turn", llm.Usage{}, nil
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: strconv.Itoa(int(n)), Name: name, Input: json.RawMessage(input)}}}, "tool_use", llm.Usage{}, nil
	}}, "test", s.m.dir, nil, 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })

	w := retestRequest(s.startFindingCheck, "POST", fid, `{}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("发起验证: %d %s", w.Code, w.Body)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider 未被调用")
	}
	// 并发重复发起 → 200 + created:false（点两下不该跑两遍 LLM）。
	dup := retestRequest(s.startFindingCheck, "POST", fid, `{}`)
	if dup.Code != http.StatusOK || !strings.Contains(dup.Body.String(), `"created":false`) {
		t.Fatalf("重复发起 %d %s", dup.Code, dup.Body)
	}
	close(release)
	waitRetestIdle(t, s)

	rows, err := s.m.pg.ListFindingChecks(fid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("历史 n=%d err=%v", len(rows), err)
	}
	if rows[0].Status != "completed" || rows[0].Verdict != "verified" {
		t.Fatalf("验证未按预期收场: %+v", rows[0])
	}
	if calls.Load() != 3 {
		t.Fatalf("LLM 调用次数异常: %d", calls.Load())
	}
	f, _ := s.m.pg.GetFinding(fid)
	if f.Status != db.FindingConfirmed {
		t.Fatalf("verified 应写回 confirmed，实际 %s", f.Status)
	}
	if f.Evidence != "original proof 1 and 1=1" {
		t.Fatal("原漏洞证据被改动了")
	}
	listing := retestRequest(s.listFindingChecks, "GET", fid, "")
	if listing.Code != 200 || strings.Contains(listing.Body.String(), `"snapshot"`) {
		t.Fatalf("历史接口 %d %s", listing.Code, listing.Body)
	}
	// 封存后不允许改写结论。
	res, err := s.findingCheckTools()[1].Call(intercept.WithConvID(t.Context(), *rows[0].ConversationID),
		json.RawMessage(`{"verdict":"false_positive","summary":"改主意","evidence":"x"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("封存后仍接受改写: %v %v", res, err)
	}
}

func TestFindingVerifyFalsePositiveDismissesNode(t *testing.T) {
	s, fid := newCheckServer(t)
	// 建一条带探索节点的 finding：误报要把节点置 dismissed，否则任务图里还挂着它。
	var expID, nodeID int64
	if err := s.m.pg.QueryRow(`INSERT INTO explorations(goal) VALUES ('验证测试') RETURNING id`).Scan(&expID); err != nil {
		t.Fatal(err)
	}
	if err := s.m.pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id, kind, payload, state)
		VALUES ($1,'finding','{"text":"误报测试"}','confirmed') RETURNING id`, expID).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`UPDATE findings SET node_id=$1 WHERE id=$2`, nodeID, fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, nodeID)
		_, _ = s.m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	var calls atomic.Int32
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		n := calls.Add(1)
		name, input := "get_finding_check_context", `{}`
		if n == 2 {
			name, input = "record_finding_check_result",
				`{"verdict":"false_positive","summary":"软 404 误报","evidence":"对照请求同样 200 且页面长度一致，命中的是通用错误页。"}`
		}
		if n > 2 {
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: strconv.Itoa(int(n)), Name: name, Input: json.RawMessage(input)}}}, "tool_use", llm.Usage{}, nil
	}}, "test", s.m.dir, nil, 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })

	if w := retestRequest(s.startFindingCheck, "POST", fid, `{}`); w.Code != http.StatusAccepted {
		t.Fatalf("发起验证: %d %s", w.Code, w.Body)
	}
	waitRetestIdle(t, s)

	f, _ := s.m.pg.GetFinding(fid)
	if f.Status != db.FindingFalsePositive {
		t.Fatalf("误报应写回 false_positive，实际 %s", f.Status)
	}
	var state string
	if err := s.m.pg.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "dismissed" {
		t.Fatalf("误报节点应为 dismissed，实际 %s", state)
	}
}

func TestFindingVerifyModeSwitchSkipsAuto(t *testing.T) {
	// finding_verify_mode=off → 自动派发跳过（内网阶段默认想关），手动入口不受影响。
	s, fid := newCheckServer(t)
	if _, err := s.m.pg.Exec(`INSERT INTO settings(key,value) VALUES ($1,'off')
		ON CONFLICT(key) DO UPDATE SET value='off'`, settingFindingVerifyMode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key=$1`, settingFindingVerifyMode) })

	s.dispatchFindingVerify(db.TaskEvent{NodeID: 1})
	rows, _ := s.m.pg.ListFindingChecks(fid)
	if len(rows) != 0 {
		t.Fatalf("off 时不该自动派发，却有 %d 条", len(rows))
	}
	if !findingVerifyAutoEnabled("auto") || findingVerifyAutoEnabled("off") {
		t.Fatal("开关判定不对：只有显式 off 才关")
	}
}

func TestFindingCheckToolsSeeded(t *testing.T) {
	s, _ := newCheckServer(t)
	for _, want := range []string{"get_finding_check_context", "record_finding_check_result"} {
		a, err := s.m.pg.GetAgentByKey(db.FindingVerifierAgentKey)
		if err != nil || a == nil || !a.Enabled {
			t.Fatalf("verifier agent 未播种: %v %v", a, err)
		}
		var n int
		if err := s.m.pg.QueryRow(`SELECT count(*) FROM tools WHERE key=$1`, want).Scan(&n); err != nil || n == 0 {
			t.Fatalf("工具 %s 未 seed: n=%d err=%v", want, n, err)
		}
	}
}

func TestFindingCheckToolsAreHostInjected(t *testing.T) {
	// 回归：工具 seed 进 tools 表只是登记，运行时还必须经 hostTools 注入。
	// 漏这一步的表现是会话里调用得到 `unknown tool "record_finding_check_result"`
	// —— 而且只有真跑一次会话才看得出来，单测全绿也照样漏。
	s, _ := newCheckServer(t)
	got, _ := s.hostTools()
	names := map[string]bool{}
	for _, tl := range got {
		names[tl.Name()] = true
	}
	for _, want := range []string{"get_finding_check_context", "record_finding_check_result"} {
		if !names[want] {
			t.Fatalf("hostTools 未注入 %s（会话里会 unknown tool）", want)
		}
	}
}
