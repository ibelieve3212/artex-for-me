package agent

// 批 2.3 chainskel 的接线验证。包本身的单测在 agent/chainskel/ 里，这里只验
// 「我们仓库的接线对不对」——把包搬过来不难，搬完没接上才是常态：
//   add_intent(chain_tags) → 意图 payload → worker 的 ForIntent / RefsGuide
//   → 注入 worker system
// 以及 planner / worker 的系统提示里确实有 L2 meta 铁律。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent/chainskel"
)

// TestPlannerSystemHasMetaRules 钉住 L2 meta 铁律进了 planner 系统提示。
func TestPlannerSystemHasMetaRules(t *testing.T) {
	got := plannerSystem("测目标", "/data", "/work")
	if !strings.Contains(got, "meta 铁律") {
		t.Fatal("planner 系统提示里没有 meta 铁律")
	}
	for _, must := range []string{
		"连续 15~25 次响应完全同质", // 信息梯度为零的量化阈值
		"换的是维度(轴)非同轴参数值",   // 正交转向
		"回显阴性从不等于漏洞阴性",     // 观测真伪
	} {
		if !strings.Contains(got, must) {
			t.Errorf("planner 铁律缺少关键约束: %s", must)
		}
	}
	if !strings.HasSuffix(got, plannerHoneypotRules) {
		t.Error("提示尾部被改动了")
	}
	// 铁律必须在蜜罐纪律之前（fork 的顺序），两条都是固定尾
	mi := strings.Index(got, chainskel.PlannerMetaRules)
	hi := strings.Index(got, plannerHoneypotRules)
	if mi < 0 || hi < 0 || mi > hi {
		t.Errorf("固定尾顺序错: metaRules@%d honeypotRules@%d", mi, hi)
	}
	t.Logf("planner 提示 %d 字节，meta 铁律 %d 字节，蜜罐纪律 %d 字节",
		len(got), len(chainskel.PlannerMetaRules), len(plannerHoneypotRules))
}

// TestWorkerSystemHasMetaRules 钉住 worker 版铁律进了 worker 系统提示。
func TestWorkerSystemHasMetaRules(t *testing.T) {
	got := workerSystem("", "", "/data", "/run", false)
	if !strings.Contains(got, "meta 铁律(观测真伪与卡住自检)") {
		t.Fatal("worker 系统提示里没有 meta 铁律")
	}
	for _, must := range []string{
		"回显阴性从不等于漏洞阴性",
		"真假分叉才是注入判据",
		"卡住=预算内零状态推进",
	} {
		if !strings.Contains(got, must) {
			t.Errorf("worker 铁律缺少关键约束: %s", must)
		}
	}
}

// TestAddIntentPersistsChainTags 端到端：走真实 add_intent 工具，确认
// chain_tags 真的落进意图 payload，并且 worker 侧能据此注入对应骨架。
func TestAddIntentPersistsChainTags(t *testing.T) {
	ts, d, _ := testToolSet(t)

	input := `{"summary":"对登录接口做 SQL 注入测试","chain_tags":["web","priv"]}`
	res, err := callAddIntent(t, ts, input)
	if err != nil {
		t.Fatalf("add_intent 失败: %v", err)
	}
	t.Logf("工具返回: %s", res)

	var payload []byte
	if err := d.DB.QueryRow(
		`SELECT payload FROM exploration_nodes WHERE kind='intent' ORDER BY id DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatalf("没找到意图节点: %v", err)
	}
	var p struct {
		Summary   string   `json:"summary"`
		ChainTags []string `json:"chain_tags"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.ChainTags) != 2 || p.ChainTags[0] != "web" || p.ChainTags[1] != "priv" {
		t.Fatalf("chain_tags 没落库: %v (payload=%s)", p.ChainTags, payload)
	}
	t.Logf("payload 里的 chain_tags = %v", p.ChainTags)

	// worker 侧：骨架与原文指引都要按 tag 出 web/priv 两类
	section := chainskel.ForIntent(payload)
	if !strings.Contains(section, `category="web"`) {
		t.Error("web 骨架没注入")
	}
	if !strings.Contains(section, `category="priv"`) {
		t.Error("priv 骨架没注入")
	}
	guide := chainskel.RefsGuideForIntent(payload)
	if !strings.Contains(guide, "skills/chains-web/refs/") || !strings.Contains(guide, "skills/chains-priv/refs/") {
		t.Errorf("L4 原文指引不对: %s", guide)
	}
	t.Logf("注入骨架 %d 字节，指引: %s", len(section), strings.TrimSpace(guide))
}

// TestAddIntentRejectsBadChainTags 钉住：非法 tag / 超 2 个是硬错误。
// 静默忽略会让骨架路由到错的类别——worker 拿着错的决策骨架执行比没有更糟。
func TestAddIntentRejectsBadChainTags(t *testing.T) {
	ts, d, taskID := testToolSet(t)

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"非法取值", `{"summary":"x","chain_tags":["webapp"]}`, "非法取值"},
		{"超过两个", `{"summary":"x","chain_tags":["web","priv","recon"]}`, "至多 2 个"},
	}
	for _, c := range cases {
		res, _ := callAddIntent(t, ts, c.input)
		if !strings.Contains(res, c.want) {
			t.Errorf("%s: 没有被拒绝，返回 %s", c.name, res)
		}
	}
	// 一条都不该建出来
	var n int
	d.DB.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE kind='intent'`, taskID).Scan(&n)
	if n != 0 {
		t.Errorf("被拒的意图仍然建了节点: %d 条", n)
	}
}

// TestAddIntentWithoutTagsFallsBackToKeywords 钉住兜底：不填 chain_tags 时
// 骨架仍按 summary 关键词注入。这是「先移植不加字段」也能跑的保证。
func TestAddIntentWithoutTagsFallsBackToKeywords(t *testing.T) {
	ts, d, _ := testToolSet(t)

	if _, err := callAddIntent(t, ts, `{"summary":"对目标做 SQL 注入与 XSS 测试"}`); err != nil {
		t.Fatalf("add_intent 失败: %v", err)
	}
	var payload []byte
	if err := d.DB.QueryRow(`SELECT payload FROM exploration_nodes WHERE kind='intent' ORDER BY id DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "chain_tags") {
		t.Errorf("没填 tags 却写了 chain_tags 字段: %s", payload)
	}
	section := chainskel.ForIntent(payload)
	if !strings.Contains(section, `category="web"`) {
		t.Errorf("关键词兜底没生效（summary 含 sql/注入/xss 应命中 web）: %s", section[:min(120, len(section))])
	}
}

// callAddIntent 调真实 add_intent 工具并回传其文本结果（失败也回文本，
// 因为这些用例验的正是「被拒时返回什么」）。
func callAddIntent(t *testing.T, ts *ToolSet, input string) (string, error) {
	t.Helper()
	res, err := ts.addIntent().Call(context.Background(), json.RawMessage(input), nil)
	return res.Flatten(), err
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
