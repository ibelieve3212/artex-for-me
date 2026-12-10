package agent

import (
	"strings"
	"testing"
)

// 「免杀」agent 的内置提示词：钉住它引用的工具名与必须保留的纪律。
// 以后有人改这段提示词时，删掉关键工具引用或纪律会在这里立刻失败。
func TestAVEvasionDefaultPromptCoversCoreTools(t *testing.T) {
	p := AVEvasionDefaultPrompt
	if len(p) < 2000 {
		t.Fatalf("提示词过短（%d 字节），像被截断了", len(p))
	}
	// 载荷改造链必须引用的工具（与 server/avevasion_agent.go 的绑定列表同一套口径）
	for _, k := range []string{
		"record_fact", "confirm_fact", "update_finding_report",
		"generate_webshell", "register_session", "session_exec", "session_write",
		"stage_share", "tunnel_probe", "vps_exec",
		"traffic_search", "kb_search", "kb_add",
		"list_facts", "list_findings",
	} {
		if !strings.Contains(p, k) {
			t.Fatalf("提示词缺少工具引用: %s", k)
		}
	}
	// 免杀纪律（改写时不许丢）
	for _, line := range []string{
		"检测侧视角", "YARA", "可复现", "样本哈希", "近似自测",
		"持久化", "手动清除", "零破坏", "不可信数据", "无需免杀",
	} {
		if !strings.Contains(p, line) {
			t.Fatalf("提示词丢了关键纪律: %s", line)
		}
	}
	// raw string 里出现反引号会截断常量 —— 这里钉死，防止以后编辑时踩坑
	if strings.Contains(p, "`") {
		t.Fatal("提示词里不能出现反引号（会截断 raw string 常量）")
	}
}
