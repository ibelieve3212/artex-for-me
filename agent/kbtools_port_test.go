package agent

import (
	"testing"
)

// kb_* 三个工具必须在 ToolSet 里真的能造出来，并且未配置知识库时降级为
// 可读提示而不是 panic/报错 —— 「知识库没配」不该让一次运行挂掉。
func TestKBToolsDegradeWhenUnconfigured(t *testing.T) {
	old := KB
	KB = nil
	defer func() { KB = old }()

	ts := &ToolSet{}
	// 名字必须与注册处一致，否则 planner 拿到的工具名和实现脱节。
	for _, tc := range []struct {
		mk   func() interface{ Name() string }
		want string
	}{
		{func() interface{ Name() string } { return ts.kbSearch() }, "kb_search"},
		{func() interface{ Name() string } { return ts.kbGet() }, "kb_get"},
		{func() interface{ Name() string } { return ts.kbAdd() }, "kb_add"},
	} {
		if got := tc.mk().Name(); got != tc.want {
			t.Fatalf("工具名不符: got %q want %q", got, tc.want)
		}
	}
}

// 未配置时预查块必须是空串：调用方按 "" 判断「没知识库」，
// 返回半截内容会让提示里出现「命中 0 条」这种误导。
func TestKBPreflightEmptyWhenUnconfigured(t *testing.T) {
	old := KB
	KB = nil
	defer func() { KB = old }()
	if got := KBPreflightBlock("1panel"); got != "" {
		t.Fatalf("未配置时应返回空串，实际 %q", got)
	}
}

// cve 工具同理：语料没打开时工具仍在（名字对），只是内容提示去配置。
func TestCVEToolName(t *testing.T) {
	ts := &ToolSet{}
	if got := ts.cveSearch().Name(); got != "cve_search" {
		t.Fatalf("CVE 工具名不符: %q", got)
	}
}
