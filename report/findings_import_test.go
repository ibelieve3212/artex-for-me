package report

import (
	"strings"
	"testing"
)

// importFixture 是 FindingsMarkdown 真实产出的**结构骨架**：标题行、四条元数据、
// 空行、概述、证据围栏、复现步骤段落、详细报告、`---` 分隔线，末尾还有一个
// 空 `---`（真实文件就是这样结尾的 —— 它曾经让解析器多吐出两条空条目）。
const importFixture = "# 漏洞发现汇总报告\n\n" +
	"- **生成时间**：2026-12-10 22:07:01\n" +
	"- **发现总数**：2 个\n\n" +
	"## 摘要\n\n" +
	"| 严重等级 | 数量 |\n| --- | --- |\n| 严重 | 0 |\n| 高危 | 1 |\n| 中危 | 1 |\n| 低危 | 0 |\n\n" +
	"## 漏洞明细\n\n" +
	"### 1. [HIGH] 示例站点 /api/settings 未鉴权\n\n" +
	"- **类别**：未授权访问\n" +
	"- **状态**：confirmed\n" +
	"- **所属任务**：批量创建：目标 https://example.com\n" +
	"- **发现时间**：2026-12-08 04:53:57\n\n" +
	"匿名 GET 直接返回 200，泄露配置。\n\n" +
	"**证据：**\n\n" +
	"```\ncurl GET http://1.2.3.4:8091/api/settings → HTTP 200\n```\n\n" +
	"**复现步骤：**\n\n" +
	"**入口**：`http://1.2.3.4:8091/api/settings`\n\n" +
	"#### 第 1 步\n\n" +
	"```http\nGET /api/settings HTTP/1.1\n```\n\n" +
	"**证据来源**：任务 117 worker 实测\n\n" +
	"**详细报告：**\n\n" +
	"# 详细报告正文\n\n" +
	"这里是很长的正文。\n\n" +
	"---\n\n" +
	"### 2. [MEDIUM] 示例商城订单越权\n\n" +
	"- **类别**：broken_access_control\n" +
	"- **状态**：pending\n" +
	"- **发现时间**：2026-12-07 18:44:02\n\n" +
	"匿名可按用户名拉取他人订单。\n\n" +
	"**证据：**\n\n" +
	"```\nPOST /api/query-orders → 2 条订单\n```\n\n" +
	"**详细报告：**\n\n" +
	"报告二正文\n\n" +
	"---\n\n"

func TestParseFindingsMarkdown(t *testing.T) {
	fs, err := ParseFindingsMarkdown(importFixture)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	// 关键回归：末尾的 `---` 不能被当成条目；每条标题只能产出一条。
	if len(fs) != 2 {
		t.Fatalf("条目数 %d，期望 2（末尾 --- 曾导致多出空条目）", len(fs))
	}

	first := fs[0]
	if first.Severity != "high" {
		t.Errorf("severity=%q，期望 high", first.Severity)
	}
	if !strings.Contains(first.Name, "/api/settings") {
		t.Errorf("name 未取到标题: %q", first.Name)
	}
	if first.VulnClass != "未授权访问" {
		t.Errorf("vulnclass=%q，期望 未授权访问", first.VulnClass)
	}
	if first.Status != "confirmed" {
		t.Errorf("status=%q，期望 confirmed", first.Status)
	}
	if got := first.CreatedAt.Format("2006-01-02 15:04:05"); got != "2026-12-08 04:53:57" {
		t.Errorf("created_at=%q，期望 2026-12-08 04:53:57（不能被导入时刻覆盖）", got)
	}
	if !strings.Contains(first.Evidence, "HTTP 200") {
		t.Errorf("证据围栏未提取出来: %q", first.Evidence)
	}
	if strings.Contains(first.Evidence, "```") {
		t.Errorf("证据里残留围栏标记: %q", first.Evidence)
	}
	if !strings.Contains(first.Report, "详细报告正文") {
		t.Errorf("详细报告未提取: %q", first.Report)
	}
	if strings.HasSuffix(strings.TrimSpace(first.Report), "---") {
		t.Errorf("详细报告尾部残留分隔线: %q", first.Report)
	}
	// 复现步骤既不属于证据也不属于详细报告，按设计并入概述，不能丢。
	if !strings.Contains(first.Summary, "复现步骤") {
		t.Errorf("概述里丢了复现步骤段落: %q", first.Summary)
	}
	if !strings.Contains(first.Summary, "泄露配置") {
		t.Errorf("概述正文丢失: %q", first.Summary)
	}

	second := fs[1]
	if second.Severity != "medium" || second.Status != "pending" {
		t.Errorf("第二条 severity/status = %q/%q，期望 medium/pending", second.Severity, second.Status)
	}
	if second.TaskDesc != "" {
		t.Errorf("文档没写所属任务，却解析出 %q", second.TaskDesc)
	}
}

func TestParseFindingsMarkdownRejectsNonReport(t *testing.T) {
	for _, doc := range []string{
		"", "just some text", "# [HIGH] 单条漏洞格式\n\n- **类别**：x\n",
	} {
		if _, err := ParseFindingsMarkdown(doc); err == nil {
			t.Errorf("非汇总报告应报错，却解析成功: %q", doc)
		}
	}
}

func TestSortImportedFindings(t *testing.T) {
	fs := []ImportedFinding{{Severity: "low"}, {Severity: "critical"}, {Severity: "medium"},
		{Severity: "high"}, {Severity: "weird"}}
	SortImportedFindings(fs)
	got := []string{}
	for _, f := range fs {
		got = append(got, f.Severity)
	}
	want := "critical high medium low weird"
	if strings.Join(got, " ") != want {
		t.Errorf("排序 %v，期望 %s", got, want)
	}
}
