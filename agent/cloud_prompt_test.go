package agent

import (
	"strings"
	"testing"
)

// 「云安全接管」agent 的内置提示词：钉住它引用的工具名与必须保留的纪律。
// 以后有人改这段提示词时，删掉关键工具引用或纪律会在这里立刻失败。
func TestCloudDefaultPromptCoversCoreTools(t *testing.T) {
	p := CloudDefaultPrompt
	if len(p) < 2000 {
		t.Fatalf("提示词过短（%d 字节），像被截断了", len(p))
	}
	// 云路径必须引用的工具（与 server/cloud_agent.go 的绑定列表同一套口径）
	for _, k := range []string{
		"add_credential", "insert_assets", "record_fact", "confirm_fact",
		"report_finding", "update_finding_report", "add_task_scope",
		"traffic_search", "traffic_get", "bind_finding_traffic",
		"kb_search", "kb_get", "kb_add",
		"register_session", "session_exec", "tunnel_deploy", "tunnel_probe", "vps_exec",
		"list_credentials", "credential_reuse_plan", "list_facts",
	} {
		if !strings.Contains(p, k) {
			t.Fatalf("提示词缺少工具引用: %s", k)
		}
	}
	// 云侧纪律（改写时不许丢）
	for _, line := range []string{
		"身份 → 权限 → 资源 → 影响", "只读", "不可信数据", "没落库的发现 = 没发生",
		"不删目标数据", "绑定", "实例元数据", "对象存储",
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
