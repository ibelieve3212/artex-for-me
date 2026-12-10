// import_findings.go —— `artex import-findings` 子命令。
//
// 用途：把一份由 `GET /api/exploration/findings/export?format=md-single` 导出的
// 「漏洞发现汇总报告」Markdown 重新灌回 findings 表。典型场景是换了机器、清了库、
// 或者别人发来一份报告，只有文档没有库。
//
// 设计取舍：
//   - 只读文件、只写 findings 表；不建任务、不建意图、不触发 agent（纯搬运）。
//   - 默认 dry-run，只有加 -apply 才真写。导库是不可逆的写操作，误跑一次就多出一批
//     重复条目，必须先看清楚要写什么。
//   - 不去重。同一份文档导入两次就是两批 —— 去重键（severity+name+created_at）
//     在真实数据里并不唯一，猜错了会把该导入的条目悄悄丢掉，比重复更糟。
//     dry-run 会把库里已有同名+同时间的条目数打出来，重复导入前能看到。
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
)

func runImportFindings(args []string) int {
	fs := flag.NewFlagSet("import-findings", flag.ContinueOnError)
	file := fs.String("file", "", "要导入的 Markdown 文件（必填）")
	dsn := fs.String("dsn", "", "PostgreSQL DSN（缺省取 ARTEX_PG_DSN / config.json）")
	apply := fs.Bool("apply", false, "真写库；不加只做 dry-run 预览")
	worker := fs.String("worker", "import", "写入 findings.worker 的值，便于事后区分导入来源")
	status := fs.String("status", "", "强制覆盖 status（缺省用文档里写的）")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `用法: artex import-findings -file <报告.md> [-apply] [选项]

  -file    要导入的 Markdown 文件（必填）
  -apply   真写库（默认只预览）
  -dsn     PostgreSQL DSN，缺省取 ARTEX_PG_DSN / config.json
  -worker  写入 findings.worker，默认 "import"
  -status  强制覆盖处置状态（缺省沿用文档里的「状态」字段）

示例:
  artex import-findings -file findings-20261210-220701.md          # 预览
  artex import-findings -file findings-20261210-220701.md -apply   # 真导入
`)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*file) == "" {
		fs.Usage()
		return 2
	}

	raw, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fail] 读取 %s: %v\n", *file, err)
		return 1
	}
	items, err := report.ParseFindingsMarkdown(string(raw))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fail] 解析失败: %v\n", err)
		return 1
	}
	report.SortImportedFindings(items)

	fmt.Printf("解析 %s\n", *file)
	fmt.Printf("  条目数 %d\n", len(items))
	bySev := map[string]int{}
	for _, it := range items {
		bySev[it.Severity]++
	}
	for _, s := range []string{"critical", "high", "medium", "low", "info"} {
		if bySev[s] > 0 {
			fmt.Printf("  %-8s %d\n", s, bySev[s])
		}
	}

	fmt.Printf("\n%-3s %-8s %-12s %-18s %s\n", "#", "严重", "状态", "发现时间", "标题")
	fmt.Printf("%s\n", strings.Repeat("-", 100))
	for i, it := range items {
		fmt.Printf("%-3d %-8s %-12s %-18s %s\n", i+1, it.Severity,
			nzStr(*status, it.Status), it.CreatedAt.Format("2006-01-02 15:04"), truncRunes(it.Name, 46))
		fmt.Printf("    类别=%s  概述=%d字  证据=%d字  报告=%d字\n",
			truncRunes(nzStr(it.VulnClass, "(无)"), 40),
			len([]rune(it.Summary)), len([]rune(it.Evidence)), len([]rune(it.Report)))
	}

	if !*apply {
		fmt.Printf("\n[dry-run] 未写库。加 -apply 真导入。\n")
		return 0
	}

	// 真写库：这里才需要连 DB，dry-run 允许在没有数据库的机器上看报告。
	if strings.TrimSpace(*dsn) == "" {
		d, src, err := db.DSN()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[fail] 没有可用 DSN: %v（用 -dsn 指定）\n", err)
			return 1
		}
		*dsn = d
		fmt.Printf("\n数据库: %s（来源 %s）\n", config.Redact(d), src)
	} else {
		fmt.Printf("\n数据库: %s（-dsn）\n", config.Redact(*dsn))
	}
	store, err := db.Open(*dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fail] 打开数据库: %v\n", err)
		return 1
	}
	defer store.Close()

	fmt.Printf("\n开始写入…\n")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "新ID\t严重\t状态\t标题")
	okCount := 0
	for _, it := range items {
		id, err := store.ImportFinding(db.ImportedFinding{
			VulnClass: it.VulnClass,
			Name:      it.Name,
			Severity:  it.Severity,
			Summary:   it.Summary,
			Evidence:  it.Evidence,
			Report:    it.Report,
			Status:    nzStr(*status, it.Status),
			Worker:    *worker,
			CreatedAt: it.CreatedAt,
		})
		if err != nil {
			tw.Flush()
			fmt.Fprintf(os.Stderr, "[fail] 写入「%s」: %v\n", it.Name, err)
			fmt.Fprintf(os.Stderr, "       已成功 %d 条，剩余 %d 条未写。\n", okCount, len(items)-okCount)
			return 1
		}
		okCount++
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", id, it.Severity,
			nzStr(*status, it.Status), truncRunes(it.Name, 50))
	}
	tw.Flush()
	fmt.Printf("\n[ok] 导入 %d 条。用 GET /api/exploration/findings 或在「发现」页查看。\n", okCount)
	fmt.Printf("     导入的条目 worker=%q，可用它区分手工导入与 agent 产出。\n", *worker)
	return 0
}

func nzStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
