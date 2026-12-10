package report

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ImportedFinding 是从一份导出的汇总 Markdown 里反解出来的一条漏洞。
//
// 存在的理由：FindingsMarkdown 是**有损单向**渲染（库 → 文档），而用户手里
// 常常只有那份文档（换机器、清了库、别人发来的报告）。要把文档收回库里就得
// 按它的版式反向解析。版式由 FindingsMarkdown 固定，格式一变这里要跟着改。
type ImportedFinding struct {
	// Name 是 `### N. [SEV] <标题>` 里的标题。
	Name string
	// Severity 归一化成小写（critical/high/medium/low/info），未知等级原样保留小写。
	Severity  string
	VulnClass string
	Status    string
	TaskDesc  string
	CreatedAt time.Time
	Summary   string
	Evidence  string
	Report    string
}

var (
	// `### 1. [HIGH] 标题`
	importHeadingRe = regexp.MustCompile(`^###\s+\d+\.\s+\[([A-Za-z]+)\]\s+(.+?)\s*$`)
	// `- **类别**：xxx`
	importMetaRe = regexp.MustCompile(`^-\s+\*\*(类别|状态|所属任务|发现时间)\*\*[：:]\s*(.*)$`)
)

const (
	importTaskTimeLayout = "2006-01-02 15:04:05"
	// 这三段是 FindingsMarkdown 的固定分隔标记。
	importEvidenceMark = "**证据：**"
	importReportMark   = "**详细报告：**"
	importSourceMark   = "**证据来源**"
)

// ParseFindingsMarkdown 把 FindingsMarkdown 产出的文档反解成若干 ImportedFinding。
//
// 解析规则（与 FindingsMarkdown 的渲染顺序一一对应）：
//  1. 以 `### N. [SEV] 标题` 切块；
//  2. 块头的 `- **类别/状态/所属任务/发现时间**：` 取元数据；
//  3. `**证据：**` 之后的第一个 ``` 围栏内容是证据；
//  4. `**详细报告：**` 之后到块尾是详细报告；
//  5. 剩下的正文（概述 + 复现步骤 + 证据来源）并入 Summary —— 宁可多留，
//     也不要在导入时把用户文档里的复现步骤丢掉。
//
// 返回的切片顺序与文档一致（即导出时的严重度排序）。
func ParseFindingsMarkdown(doc string) ([]ImportedFinding, error) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")

	var (
		out   []ImportedFinding
		cur   *ImportedFinding // 当前正在解析的条目
		buf   []string
		block int // 已开始的条目序号（报错定位用）
	)
	flush := func() error {
		if cur == nil {
			return nil
		}
		f, err := parseFindingBlock(buf)
		if err != nil {
			return fmt.Errorf("第 %d 条（%s）：%w", block, firstLine(buf), err)
		}
		out = append(out, f)
		cur = nil
		return nil
	}

	for _, ln := range lines {
		if importHeadingRe.MatchString(ln) {
			if err := flush(); err != nil {
				return nil, err
			}
			// 这里不能先 append 一个占位条目再让 flush 追加解析结果 ——
			// 那会把每条漏洞算成两条（一条空壳）。只用 cur 做状态标记。
			cur = &ImportedFinding{}
			block++
			buf = []string{ln}
			continue
		}
		if cur != nil {
			buf = append(buf, ln)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("文档里没有 `### N. [SEV] 标题` 形式的漏洞条目，" +
			"确认它是「漏洞发现汇总报告」而不是单条漏洞或 CSV")
	}
	return out, nil
}

// parseFindingBlock 解析单条漏洞的正文块。
func parseFindingBlock(lines []string) (ImportedFinding, error) {
	var f ImportedFinding
	var rest []string

	for i, ln := range lines {
		if m := importHeadingRe.FindStringSubmatch(ln); m != nil {
			f.Severity = strings.ToLower(m[1])
			f.Name = strings.TrimSpace(m[2])
			rest = append(rest, lines[i+1:]...)
			return finishFinding(&f, rest)
		}
	}
	return f, fmt.Errorf("块内找不到 `### N. [SEV] 标题` 标题行")
}

// finishFinding 从去掉标题行后的正文里抽出元数据与三段正文。
func finishFinding(f *ImportedFinding, lines []string) (ImportedFinding, error) {
	// 元数据行只出现在块头连续几行里。导出格式在标题后总会留一个空行，
	// 所以循环里对空行 continue（不能当成「元数据段结束」），
	// 真正的结束条件是「第一行既非空、也不是元数据」的正文。
	var body []string
	i := 0
	for ; i < len(lines); i++ {
		ln := lines[i]
		if strings.TrimSpace(ln) == "" {
			continue
		}
		m := importMetaRe.FindStringSubmatch(ln)
		if m == nil {
			break
		}
		val := strings.TrimSpace(m[2])
		switch m[1] {
		case "类别":
			f.VulnClass = val
		case "状态":
			f.Status = val
		case "所属任务":
			f.TaskDesc = val
		case "发现时间":
			if t, err := time.ParseInLocation(importTaskTimeLayout, val, time.Local); err == nil {
				f.CreatedAt = t
			}
		}
	}
	body = append(body, lines[i:]...)

	text := strings.Join(body, "\n")

	// 详细报告：最后一个 `**详细报告：**` 之后到块尾。
	if i := strings.LastIndex(text, importReportMark); i >= 0 {
		f.Report = trimItemTail(text[i+len(importReportMark):])
		text = text[:i]
	}

	// 证据：`**证据：**` 之后的第一个围栏块。
	if i := strings.Index(text, importEvidenceMark); i >= 0 {
		after := text[i+len(importEvidenceMark):]
		if code, rest, ok := cutFence(after); ok {
			f.Evidence = code
			// 围栏之后剩下的（复现步骤 / 证据来源）仍算正文，并回 Summary。
			text = text[:i] + "\n" + rest
		} else {
			text = text[:i] + "\n" + after
		}
	}

	f.Summary = strings.TrimSpace(text)
	if f.Status == "" {
		f.Status = "pending"
	}
	if f.Severity == "" {
		f.Severity = "info"
	}
	if f.Name == "" {
		f.Name = f.VulnClass
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now()
	}
	return *f, nil
}

// cutFence 取出 markdown 里第一个 ``` 围栏的内容，并返回围栏之后的剩余文本。
func cutFence(s string) (code, rest string, ok bool) {
	start := strings.Index(s, "```")
	if start < 0 {
		return "", s, false
	}
	// 跳过 ``` 所在行剩余的字符（允许 ```text 这种带语言标记的写法）。
	nl := strings.IndexByte(s[start:], '\n')
	if nl < 0 {
		return "", s, false
	}
	body := s[start+nl+1:]
	end := strings.Index(body, "```")
	if end < 0 {
		return "", s, false
	}
	return strings.TrimRight(body[:end], "\n"), body[end+3:], true
}

// trimItemTail 去掉块尾的分隔线与空白（FindingsMarkdown 用 `---` 分隔条目）。
func trimItemTail(s string) string {
	s = strings.TrimRight(s, "\n")
	for {
		t := strings.TrimRight(s, " \t")
		if !strings.HasSuffix(t, "---") {
			break
		}
		s = strings.TrimRight(strings.TrimSuffix(t, "---"), "\n")
	}
	return strings.TrimSpace(s)
}

func firstLine(lines []string) string {
	for _, ln := range lines {
		if strings.TrimSpace(ln) != "" {
			if r := []rune(strings.TrimSpace(ln)); len(r) > 40 {
				return string(r[:40]) + "…"
			}
			return strings.TrimSpace(ln)
		}
	}
	return "(空)"
}

// SortImportedFindings 按严重度（严重→低）排列，与导出报告的顺序一致。
func SortImportedFindings(fs []ImportedFinding) {
	rank := map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}
	sort.SliceStable(fs, func(i, j int) bool {
		ri, ok1 := rank[fs[i].Severity]
		rj, ok2 := rank[fs[j].Severity]
		if !ok1 {
			ri = 9
		}
		if !ok2 {
			rj = 9
		}
		return ri < rj
	})
}
