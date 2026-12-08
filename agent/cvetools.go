package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/Autumn-27/artex/kb"
	actool "github.com/Autumn-27/norma/tool"
)

// CVE 是进程级的 CVE 语料客户端。nil = 这个部署没带语料，工具不注册。
var CVE *kb.CVEClient

// OpenCVE 打开语料并在失败时只记日志、不阻断启动。
// dir 是 knowledge.db 所在目录，cve.db 跟它同级。
func OpenCVE(dir string) {
	if dir == "" {
		return
	}
	c, err := kb.OpenCVE(strings.TrimSuffix(dir, "/") + "/cve.db")
	if err != nil {
		log.Printf("[cve] 打开语料失败（工具不注册）: %v", err)
		return
	}
	if c == nil {
		return // 文件不存在，静默跳过
	}
	CVE = c
	log.Printf("[cve] 语料已加载：%d 条（%s）", c.Count(), strings.Join(c.Years(), " "))
}

// CloseCVE 关掉语料连接（同步前要放开写锁）。
func CloseCVE() {
	if CVE != nil {
		_ = CVE.Close()
		CVE = nil
	}
}

// CVEPath 返回当前语料文件路径（同步要用）。
func CVEPath() string {
	if CVE == nil {
		return ""
	}
	return CVE.Path()
}

// cveSearch 是给 agent 用的 CVE 检索工具。
//
// 和 kb_search 的分工写在描述里，避免模型搞混：
//
//	kb_search   自己打过、验证过的 POC —— 「怎么打」
//	cve_search  公开 CVE 语料 —— 「有什么洞可打」
//
// 正确用法是先 cve_search 摸清目标组件的已知漏洞面，再 kb_search 看手上有没有现成弹药。
func (t *ToolSet) cveSearch() actool.CoreTool {
	return readTool("cve_search",
		"检索本地 CVE 语料（19 万条，2022-2026，离线秒级）。"+""+
			"用途：看到目标跑某个组件（PAN-OS / Struts2 / ThinkPHP / Log4j / 1Panel …），"+""+
			"先查它有哪些公开 CVE，再决定往哪个方向打。\n"+
			"和 kb_search 的区别：cve_search 查「有什么洞」（公开语料，不含利用代码）；"+""+
			"kb_search 查「怎么打」（自己验证过的 POC/EXP）。\n"+
			"先用本工具摸面，再用 kb_search 找弹药。",
		obj(map[string]any{
			"q":       str("关键词：产品名 / 组件名 / 漏洞类型，如 \"PAN-OS\" \"command injection\" \"Struts2\"（留空则按其它条件浏览）"),
			"vendor":  str("可选：厂商名子串，如 \"Apache\" \"Palo Alto\""),
			"product": str("可选：产品名子串，如 \"Log4j\" \"ThinkPHP\""),
			"year":    intp("可选：只查某一年，如 2024"),
			"limit":   intp("可选：最多返回条数，默认 20，上限 100"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if CVE == nil {
				return actool.Errorf("本部署未附带 CVE 语料（redteam/cve.db 不存在）"), nil
			}
			var a struct {
				Q       string `json:"q"`
				Vendor  string `json:"vendor"`
				Product string `json:"product"`
				Year    int    `json:"year"`
				Limit   int    `json:"limit"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}

			entries, err := CVE.Search(kb.CVEOpts{
				Query:   a.Q,
				Vendor:  a.Vendor,
				Product: a.Product,
				Year:    a.Year,
				Limit:   a.Limit,
			})
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if len(entries) == 0 {
				// 空结果也要说清"是没命中"而不是"工具坏了"
				var cond []string
				if a.Q != "" {
					cond = append(cond, "q="+a.Q)
				}
				if a.Vendor != "" {
					cond = append(cond, "vendor="+a.Vendor)
				}
				if a.Product != "" {
					cond = append(cond, "product="+a.Product)
				}
				if a.Year > 0 {
					cond = append(cond, fmt.Sprintf("year=%d", a.Year))
				}
				return actool.Text(fmt.Sprintf("CVE 语料里没有命中（%s）。\n"+
					"可以换个写法：产品名去掉版本号（\"Log4j\" 而不是 \"Log4j 2.14.1\"）、"+""+
					"用厂商名（vendor=\"Apache\"）、或只留一个关键词。", strings.Join(cond, " "))), nil
			}

			var b strings.Builder
			fmt.Fprintf(&b, "命中 %d 条（语料 2022-2026，共 %d 条）：\n\n", len(entries), CVE.Count())
			for i, e := range entries {
				fmt.Fprintf(&b, "%d. **%s**", i+1, e.ID)
				if e.Published != "" {
					fmt.Fprintf(&b, "  %s", e.Published)
				}
				b.WriteString("\n")
				if e.Vendor != "" || e.Products != "" {
					fmt.Fprintf(&b, "   厂商/产品：%s / %s\n", orDash(e.Vendor), orDash(e.Products))
				}
				desc := e.Desc
				if len([]rune(desc)) > 400 {
					desc = string([]rune(desc)[:400]) + "…"
				}
				fmt.Fprintf(&b, "   描述：%s\n", desc)
				if len(e.Refs) > 0 {
					fmt.Fprintf(&b, "   参考：%s\n", strings.Join(e.Refs, " "))
				}
				b.WriteString("\n")
			}
			b.WriteString("下一步：命中里挑出和目标版本对得上的，用 kb_search 查有没有现成的 POC/EXP；")
			b.WriteString("没有就按漏洞类型去对应技能里找打法。")
			return actool.Text(b.String()), nil
		})
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
