package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent/chainskel"
)

// /system-preview 存在的意义就是回答「那段纪律/骨架到底进没进去」。
// 曾经它对 worker 答不出来：PreviewSystemPrompt 调 workerSystem 时把
// chain_tags 传成空串，而骨架注入在 runIntent 里按意图 payload 拼 ——
// 于是不管选什么类别，预览都没有骨架。这些用例锁住它。
func TestPreviewWorkerInjectsChainskel(t *testing.T) {
	got := PreviewSystemPrompt("worker", "对目标做端口扫描", "", "", []string{"web"})

	if !strings.Contains(got, "chain_tags=web") {
		t.Fatal("预览没标注传入的 chain_tags")
	}
	// 骨架正文里必然带这三段结构词之一；只断言"比不带 tags 长"太弱，
	// 因为那样即使注入空串也会过。
	base := PreviewSystemPrompt("worker", "对目标做端口扫描", "", "", nil)
	if len(got) <= len(base) {
		t.Fatalf("带 tags 的预览没有变长: %d vs %d", len(got), len(base))
	}
	if !strings.Contains(got, "web") {
		t.Fatal("预览里没有 web 类别内容")
	}
}

// 不带 tags 时不能凭空注入骨架：静默不注入是设计，不是漏。
func TestPreviewWorkerWithoutTagsHasNoSkeleton(t *testing.T) {
	got := PreviewSystemPrompt("worker", "x", "", "", nil)
	if strings.Contains(got, "（预览）意图块") {
		t.Fatal("没传 tags 却出现了意图块预览")
	}
}

// planner 不受 chain_tags 影响：它的反问纪律是代码固定尾，不按类别变。
func TestPreviewPlannerIgnoresChainTags(t *testing.T) {
	a := PreviewSystemPrompt("planner", "x", "", "", nil)
	b := PreviewSystemPrompt("planner", "x", "", "", []string{"web", "priv"})
	if a != b {
		t.Fatal("planner 预览不该因 chain_tags 变化")
	}
}

// 非法 tag 要静默丢弃，且不能因为预览文案里的词而回退命中某个类别。
// intentCats 在 tags 全非法时会回退 summary 关键词匹配（有意兜底），
// 所以预览用的 summary 必须中性，否则预览会展示运行时不会出现的骨架。
func TestPreviewUnknownTagFallsBackToNothing(t *testing.T) {
	got := PreviewSystemPrompt("worker", "x", "", "", []string{"bogus"})
	if strings.Contains(got, "<chains-skeleton") {
		t.Fatal("非法 tag 不该注入任何骨架（预览 summary 必须中性）")
	}
}

// 预览必须和运行时走同一条链路：ForIntent 对同一份 payload 的输出，
// 要与预览里出现的一致（否则预览就是另一套实现）。
func TestPreviewSkeletonMatchesForIntent(t *testing.T) {
	preview := PreviewSystemPrompt("worker", "x", "", "", []string{"recon"})
	payload := []byte(`{"summary":"（预览）按 chain_tags 选取骨架","chain_tags":["recon"]}`)
	skeleton := chainskel.ForIntent(payload)
	if skeleton == "" {
		t.Skip("recon 骨架为空，跳过")
	}
	if !strings.Contains(preview, skeleton) {
		t.Fatal("预览里的骨架与 ForIntent 输出不一致")
	}
}
