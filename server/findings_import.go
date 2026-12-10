package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
)

// findingsImportMaxBytes 是导入请求体上限。真实汇总报告含详细报告全文，
// 几十条也就几百 KB；给 32MB 足够宽松，同时挡住误传的大文件。
const findingsImportMaxBytes = 32 << 20

// findingsImport 把一份「漏洞发现汇总报告」Markdown 灌回 findings 表。
//
// 请求体两种形态：
//   - Content-Type: text/markdown（或 text/plain）→ 整个 body 就是文档；
//   - application/json → {"markdown": "...", "apply": bool, "worker": "...", "status": "..."}。
//
// apply=false（缺省）只解析并回报将要写入的条目，不动库 —— 导入不可逆，
// 必须先让人看清要写什么。响应里带解析出的每条概要，前端可先展示确认。
//
// 注意：这里不建 task、不建 intent。文档里的「所属任务」只是描述文字，
// 没有可对应的真实任务行；硬猜一个 task_id 会让漏洞挂到无关任务上。
func (s *Server) findingsImport(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库未就绪")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, findingsImportMaxBytes))
	if err != nil {
		writeErr(w, 400, "读取请求体失败: "+err.Error())
		return
	}

	doc := string(body)
	apply := false
	worker := "import"
	forceStatus := ""
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		var req struct {
			Markdown string `json:"markdown"`
			Apply    bool   `json:"apply"`
			Worker   string `json:"worker"`
			Status   string `json:"status"`
			DryRun   *bool  `json:"dry_run"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, 400, "JSON 解析失败: "+err.Error())
			return
		}
		doc = req.Markdown
		apply = req.Apply
		// dry_run 是 apply 的显式反面；两者同时给出时 dry_run 优先（更安全）。
		if req.DryRun != nil && *req.DryRun {
			apply = false
		}
		if strings.TrimSpace(req.Worker) != "" {
			worker = req.Worker
		}
		forceStatus = strings.TrimSpace(req.Status)
	}
	if strings.TrimSpace(doc) == "" {
		writeErr(w, 400, "没有收到 Markdown 内容")
		return
	}

	items, err := report.ParseFindingsMarkdown(doc)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	report.SortImportedFindings(items)

	type importedRow struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Severity  string `json:"severity"`
		Status    string `json:"status"`
		VulnClass string `json:"vulnclass"`
		CreatedAt string `json:"created_at"`
	}
	rows := make([]importedRow, 0, len(items))
	for _, it := range items {
		status := it.Status
		if forceStatus != "" {
			status = forceStatus
		}
		row := importedRow{
			Name: it.Name, Severity: it.Severity, Status: status,
			VulnClass: it.VulnClass, CreatedAt: it.CreatedAt.Format("2006-01-02 15:04:05"),
		}
		if apply {
			id, err := s.m.pg.ImportFinding(db.ImportedFinding{
				VulnClass: it.VulnClass, Name: it.Name, Severity: it.Severity,
				Summary: it.Summary, Evidence: it.Evidence, Report: it.Report,
				Status: status, Worker: worker, CreatedAt: it.CreatedAt,
			})
			if err != nil {
				writeErr(w, 500, "写入「"+it.Name+"」失败: "+err.Error())
				return
			}
			row.ID = id
		}
		rows = append(rows, row)
	}

	writeJSON(w, 200, map[string]any{
		"applied": apply,
		"count":   len(rows),
		"items":   rows,
		"hint": map[bool]string{
			false: "dry-run：没有写库。确认无误后带 apply=true 再调一次。",
			true:  "已写入。重复导入同一份文档会产生重复条目（导入不做去重）。",
		}[apply],
	})
}
