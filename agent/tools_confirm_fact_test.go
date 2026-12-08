// tools_confirm_fact_test.go 钉住「阴性结论自动降级 + confirm_fact 升级」这条配套链。
//
// 单有降级没有出口，图谱里就只能有 inferred，规划者拿不到可依据的结论；
// 单有出口没有降级，模型自报 observed 的"端口不可用"会直接当事实用。
// 两个方向都要测。
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// factFixture 是一次测试的固定装置：真 PG + 真探索图。
type factFixture struct {
	ts    *ToolSet
	ctx   context.Context
	store *db.ExplorationStore
	expID int64
}

func newFactFixture(t *testing.T) *factFixture {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	expID, err := pg.CreateExploration("confirm-fact-test", "confirm-fact")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM exploration_nodes WHERE exploration_id=$1`, expID) })
	store := pg.Exploration(expID)
	return &factFixture{ts: NewToolSet(store, "worker"), ctx: ctx, store: store, expID: expID}
}

// recordFact 调一次 record_fact，返回工具文本。
func (f *factFixture) recordFact(t *testing.T, args map[string]any) string {
	t.Helper()
	args["exploration_id"] = f.expID
	raw, _ := json.Marshal(args)
	res, err := f.ts.recordFact().Call(f.ctx, raw, nil)
	if err != nil {
		t.Fatalf("record_fact 调用失败：%v", err)
	}
	if res.IsError {
		t.Fatalf("record_fact 报错：%s", resultText(res))
	}
	return resultText(res)
}

// lastFact 取最近一条 fact 节点。
func (f *factFixture) lastFact(t *testing.T) *db.Node {
	t.Helper()
	nodes, err := f.store.Nodes(200)
	if err != nil {
		t.Fatal(err)
	}
	var got *db.Node
	for _, n := range nodes {
		if n.Kind == db.KindFact {
			got = n
		}
	}
	if got == nil {
		t.Fatal("没写出 fact 节点")
	}
	return got
}

func factPayload(t *testing.T, n *db.Node) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		t.Fatalf("payload 解析失败：%v（%s）", err, n.Payload)
	}
	return p
}

// TestNegativeConclusionDowngraded 自报 observed 的阴性结论必须被降为 inferred。
func TestNegativeConclusionDowngraded(t *testing.T) {
	f := newFactFixture(t)
	txt := f.recordFact(t, map[string]any{
		"summary":    "目标 8080 端口不可用",
		"detail":     "curl 连接被拒",
		"evidence":   "curl 10.0.0.5:8080 -> connection refused",
		"confidence": "observed",
	})
	p := factPayload(t, f.lastFact(t))
	if c, _ := p["confidence"].(string); c != FactConfidenceInferred {
		t.Fatalf("阴性结论应降为 inferred，实际 %q（返回=%s）", c, txt)
	}
	if txt == "" {
		t.Fatal("降级必须回一句提示，否则模型不知道被降了")
	}
}

// TestPositiveObservedKept 正向结论不动：降级只针对阴性关键词。
func TestPositiveObservedKept(t *testing.T) {
	f := newFactFixture(t)
	f.recordFact(t, map[string]any{
		"summary":    "识别出 nginx 1.25 与 Vue3",
		"detail":     "Server: nginx/1.25.3",
		"evidence":   "curl -sI -> Server: nginx/1.25.3",
		"confidence": "observed",
	})
	p := factPayload(t, f.lastFact(t))
	if c, _ := p["confidence"].(string); c != FactConfidenceObserved {
		t.Fatalf("正向结论不该被动过，实际 %q", c)
	}
}

// TestSelfReportedInferredUntouched 模型自己标 inferred 的，系统不重复处理。
func TestSelfReportedInferredUntouched(t *testing.T) {
	f := newFactFixture(t)
	f.recordFact(t, map[string]any{
		"summary":    "疑似被封禁",
		"detail":     "响应变慢",
		"evidence":   "curl 超时 10s",
		"confidence": "inferred",
	})
	p := factPayload(t, f.lastFact(t))
	if c, _ := p["confidence"].(string); c != FactConfidenceInferred {
		t.Fatalf("自报 inferred 应保持 inferred，实际 %q", c)
	}
}

// TestConfirmFactUpgradesAndIsIdempotent 降级后的出口：能升回 confirmed，且重复调用幂等。
func TestConfirmFactUpgradesAndIsIdempotent(t *testing.T) {
	f := newFactFixture(t)
	f.recordFact(t, map[string]any{
		"summary":    "目标端口不可用",
		"evidence":   "conn refused",
		"confidence": "observed",
	})
	fact := f.lastFact(t)
	if c, _ := factPayload(t, fact)["confidence"].(string); c != FactConfidenceInferred {
		t.Fatalf("前置条件不成立：应为 inferred，实际 %q", c)
	}

	call := func() string {
		res, err := f.ts.confirmFact().Call(f.ctx,
			json.RawMessage(fmt.Sprintf(`{"fact_id":%d}`, fact.ID)), nil)
		if err != nil {
			t.Fatalf("confirm_fact 调用失败：%v", err)
		}
		if res.IsError {
			t.Fatalf("confirm_fact 报错：%s", resultText(res))
		}
		return resultText(res)
	}

	call()
	got, err := f.store.GetNode(fact.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := factPayload(t, got)
	if c, _ := p["confidence"].(string); c != FactConfidenceConfirmed {
		t.Fatalf("应升为 confirmed，实际 %q", c)
	}
	if p["confirmed_by"] == nil || p["confirmed_at"] == nil {
		t.Fatalf("缺审计字段 confirmed_by/confirmed_at：%s", got.Payload)
	}

	// 幂等：再调一次不报错，且明确告知已是 confirmed
	if txt := call(); !strings.Contains(txt, "已是 confirmed") {
		t.Fatalf("重复确认应幂等并说明，实际返回：%s", txt)
	}
}

// TestConfirmFactRejectsNonFact 不存在的 id / 非 fact 节点必须拒绝，不能静默成功。
func TestConfirmFactRejectsNonFact(t *testing.T) {
	f := newFactFixture(t)
	res, err := f.ts.confirmFact().Call(f.ctx,
		json.RawMessage(`{"fact_id":999999999}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("非 fact 节点却确认成功：%s", resultText(res))
	}
	if !strings.Contains(resultText(res), "事实节点") {
		t.Fatalf("报错没说清原因：%s", resultText(res))
	}
}

// TestConfirmFactRegistered 确认它真的进了 worker/mainagent 的工具集 ——
// 常量写好了但没注册，模型永远调不到（这个项目里已经重复犯过两次）。
func TestConfirmFactRegistered(t *testing.T) {
	ts := NewToolSet(nil, "worker")
	has := func(tools []interface{ Name() string }) bool { return false }
	_ = has
	found := false
	for _, tool := range ts.WorkerTools() {
		if tool.Name() == "confirm_fact" {
			found = true
		}
	}
	if !found {
		t.Fatal("confirm_fact 没进 WorkerTools：降级就没有出口")
	}
	found = false
	for _, tool := range ts.MainAgentTools() {
		if tool.Name() == "confirm_fact" {
			found = true
		}
	}
	if !found {
		t.Fatal("confirm_fact 没进 MainAgentTools")
	}
}
