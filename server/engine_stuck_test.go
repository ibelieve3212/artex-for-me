package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/agent/chainskel"
)

// 停滞检测在 steerHooks 上的接线：PostToolUse 喂入、PreToolUse 拦截注入。
// 检测器本身的纯函数逻辑见 agent/stuck_test.go，这里只验「接上了没有」。

// 把阈值压到几步的小检测器，避免用例要喂十几次。
func smallStuck() *agent.StuckDetector {
	d := agent.NewStuckDetector(agent.StuckConfig{
		Window: 10, SigPrefix: 200,
		SameSigTrigger: 3, FailTrigger: 4, FailSimilarity: 0.8,
		Cooldown: 2, MaxFires: 3,
	})
	return d
}

// 拦截页：同一段内容重复吐才是「同质」的真正形态。变化的只有时间戳和请求 id
// —— 这两样正是归一化要抹掉的东西，抹不掉就会把同质误当成不同。
const stuckSampleBody = `{"code":404,"message":"Not Found","ts":"2026-01-01 10:00:00","request_id":"%s"}`

// stuckVolatile 造一个只差请求 id 的响应（id 用长 hex，归一会抹成 <hex>）。
func stuckVolatile(i int) []byte {
	return []byte(strings.Replace(stuckSampleBody, "%s", fmt.Sprintf("%016x", 0xa1b2c3d400000000+uint64(i)), 1))
}

func TestSteerHooksNilDrainNoPanic(t *testing.T) {
	// planner / main agent 没有实时纠偏队列（drain == nil）。曾经的写法直接调用
	// h.drain()，nil func 调用 panic —— 空转续跑与纠偏是两件事，不能因为没接纠偏
	// 就让整个 hook 不可用。
	h := steerHooks{det: smallStuck()}
	blocked, _, _ := h.PreToolUse(context.Background(), "run_nuclei", nil)
	if blocked {
		t.Fatal("空队列时不该拦截")
	}
	// 喂满阈值后仍然不该 panic，且要能拦下来。
	for i := 0; i < 3; i++ {
		h.PostToolUse(context.Background(), "run_nuclei", nil, stuckVolatile(i), false)
	}
	blocked, msg, _ := h.PreToolUse(context.Background(), "run_nuclei", nil)
	if !blocked {
		t.Fatal("同质响应达到阈值后应拦截下一次工具调用")
	}
	if !strings.Contains(msg, "停滞检测") {
		t.Fatalf("注入消息缺少停滞检测标记: %q", msg)
	}
}

func TestSteerHooksStuckFiresCallback(t *testing.T) {
	h := steerHooks{det: smallStuck()}
	var got []*agent.StuckEvent
	h.onStuck = func(ev *agent.StuckEvent) { got = append(got, ev) }

	for i := 0; i < 3; i++ {
		h.PostToolUse(context.Background(), "http_request", nil, stuckVolatile(i), false)
	}
	if len(got) != 1 {
		t.Fatalf("onStuck 应回调 1 次，实际 %d 次", len(got))
	}
	ev := got[0]
	if ev.Kind != "same_signature" || ev.Tool != "http_request" || ev.N != 1 {
		t.Fatalf("事件字段不对: %+v", ev)
	}
	// 干预消息全文可直接进 trace，抽查关键要素。
	full := agent.StuckIntervention(*ev)
	for _, want := range []string{"停滞检测", "信息梯度为零", "签名"} {
		if !strings.Contains(full, want) {
			t.Fatalf("干预消息缺少 %q: %s", want, full)
		}
	}
}

func TestSteerHooksPivotHintAppended(t *testing.T) {
	// 真实意图载荷：chain_tags 走 chainskel 的类别路由，转向建议随之带出。
	h := steerHooks{det: smallStuck()}
	payload, _ := json.Marshal(map[string]any{
		"summary":    "对所有端口重复跑同一份 nuclei 模板",
		"chain_tags": []string{"web"},
	})
	h.det.PivotHint = pivotHintOf(payload)
	if h.det.PivotHint == "" {
		t.Fatal("web 类意图应带出转向建议")
	}
	for i := 0; i < 3; i++ {
		h.PostToolUse(context.Background(), "run_nuclei", nil, stuckVolatile(i), false)
	}
	_, msg, _ := h.PreToolUse(context.Background(), "run_nuclei", nil)
	if !strings.Contains(msg, "停滞检测") {
		t.Fatalf("缺停滞检测正文: %q", msg)
	}
	if !strings.Contains(msg, "转向") && !strings.Contains(msg, "换") {
		t.Fatalf("类别化转向建议没拼进去: %q", msg)
	}
}

func TestSteerHooksDifferentOutputNoIntervention(t *testing.T) {
	// 反向用例：信息梯度一直在变就不该打断 —— 误报会白白掐掉正常调查。
	h := steerHooks{det: smallStuck()}
	diffs := []string{
		`{"status":200,"bytes":812,"title":"后台登录页"}`,
		`{"status":302,"location":"/dashboard"}`,
		`{"status":403,"body":"Forbidden: WAF blocked by rule 942100 sql injection"}`,
		`{"status":200,"bytes":91204,"title":"phpMyAdmin 版本 4.8.1 登录"}`,
		`{"status":500,"trace":"panic: runtime error: index out of range at handler.go:88"}`,
		`{"status":200,"title":"目录遍历成功，列出 /etc/passwd 共 41 行"}`,
	}
	for _, body := range diffs {
		h.PostToolUse(context.Background(), "http_request", nil, []byte(body), false)
	}
	if blocked, msg, _ := h.PreToolUse(context.Background(), "http_request", nil); blocked {
		t.Fatalf("响应各不相同不该拦截，却注入了: %q", msg)
	}
}

// pivotHintOf 走真实 chainskel 路由，避免测试里硬编码转向文案。
func pivotHintOf(payload []byte) string {
	return chainskel.PivotHintsForIntent(payload, 3)
}
