// worker_discipline_test.go 钉住「落马优先 / 会话登记铁律 / 内网期纪律」三段
// 提示词纪律的进入条件。
//
// 为什么值得单独测：这三段是纯文本，写错了不会有编译错误、不会有运行时报错，
// 只会在真实任务里表现为「agent 明明有工具却从不落地立足点」。而内网段落
// 一旦无条件进入正文，没有立足点的任务会看到「本任务已有立足点」这种假前提。
package agent

import (
	"strings"
	"testing"
)

// TestShellRulesAlwaysInWorkerPrompt 落马优先与会话登记铁律是无条件段：
// 没有它们，agent 看到上传点只会记一条漏洞，不会去落马、不会去登记会话。
func TestShellRulesAlwaysInWorkerPrompt(t *testing.T) {
	sys := workerSystem("", "", t.TempDir(), t.TempDir(), false)

	for _, want := range []string{
		"落马优先",
		"会话登记铁律",
		"register_session",
		"generate_webshell",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("基础 worker 正文里缺 %q —— 这条纪律不会生效", want)
		}
	}
	// 内网纪律不能无条件出现：没有立足点的任务看到它就是个假前提
	if strings.Contains(sys, "内网期纪律") {
		t.Error("非内网期正文里出现了内网期纪律 —— 会告诉模型「本任务已有立足点」")
	}
}

// TestIntranetRulesOnlyInIntranetPrompt 内网期才多出内网纪律与红线尾。
func TestIntranetRulesOnlyInIntranetPrompt(t *testing.T) {
	sys := workerSystem("", "", t.TempDir(), t.TempDir(), true)

	for _, want := range []string{
		"内网期纪律",
		"被动优先",
		"新网段先审批",
		"session_recon",
		"内网红线",
		"safe_mode",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("内网期正文里缺 %q", want)
		}
	}
	// 落马优先/会话登记两条在变体里也必须还在（变体正文 = 基础正文 + 内网段）
	for _, want := range []string{"落马优先", "会话登记铁律"} {
		if !strings.Contains(sys, want) {
			t.Errorf("内网变体丢掉了基础纪律 %q", want)
		}
	}
}

// TestIntranetRulesSurviveDBBodyEdit 红线尾是代码固定段：改 DB 正文也删不掉。
func TestIntranetRulesSurviveDBBodyEdit(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	// 模拟运维把 DB 正文改成一句废话
	PromptOverride = func(key string) (string, bool) {
		if key == "worker.intranet" {
			return "只有这一句，纪律全被删了。", true
		}
		return "", false
	}
	sys := workerSystem("", "", t.TempDir(), t.TempDir(), true)
	if !strings.Contains(sys, "只有这一句") {
		t.Fatal("DB 正文没生效，测的前提不成立")
	}
	// 正文被覆盖后，代码固定尾仍要在
	for _, want := range []string{"内网红线", "会话发现", "落马优先", "会话登记铁律"} {
		if !strings.Contains(sys, want) {
			t.Errorf("DB 正文被改后 %q 消失了 —— 固定尾没兜住", want)
		}
	}
}

// TestRenderSystemVariantFallsBack 变体不存在时退回基础链，不返回空正文。
func TestRenderSystemVariantFallsBack(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(string) (string, bool) { return "", false }
	got := renderSystemVariant("worker", "intranet", "DEFAULT-BODY", WorkerVars{})
	if got != "DEFAULT-BODY" {
		t.Fatalf("无覆盖时应退回默认正文，实际 %q", got)
	}
}

// TestPreviewIncludesDiscipline 预览必须和运行时逐字一致：
// 运维在预览页看不到纪律段，就会误判「这段到底进没进去」。
func TestPreviewIncludesDiscipline(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(string) (string, bool) { return "", false }

	base := PreviewSystemPrompt("worker", "t", t.TempDir(), t.TempDir(), nil)
	if !strings.Contains(base, "会话登记铁律") {
		t.Error("worker 预览里没有会话登记铁律")
	}
	in := PreviewSystemPrompt("worker.intranet", "t", t.TempDir(), t.TempDir(), nil)
	if !strings.Contains(in, "内网期纪律") {
		t.Error("worker.intranet 预览里没有内网期纪律")
	}
	if !strings.Contains(in, "内网红线") {
		t.Error("worker.intranet 预览里没有内网红线尾")
	}
}
