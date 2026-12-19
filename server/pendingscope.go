package server

// 待授权范围的 API 与侦察侧登记。
//
// 两条入口：
//
//	add_task_scope（agent/tools_insert.go）想加一条不归属于现有基线的范围时，
//	不再直接写 task_scope，而是登记成 pending_scope，等人工批。
//
//	内网被动侦察（session_recon.go）发现基线之外的新网段时，按 /24 聚合登记，
//	同样是等人批。
//
// 批准 = 人工以 source='manual' 写进 task_scope 扩范围（manual 才是真基线，
// 不会被 auto 污染）；驳回只翻状态，同一条目不再累计 hits，避免同一个网段被
// 反复发现造成的重复骚扰。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// pendingScopeList 列出单个任务的待授权登记。?all=1 连已处置的一起给。
func (s *Server) pendingScopeList(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	as := s.m.Assets()
	if as == nil {
		writeErr(w, 503, "asset store 未启用")
		return
	}
	taskID, _ := strconv.ParseInt(t.ID, 10, 64)
	all := r.URL.Query().Get("all")
	rows, err := as.ListPendingScope(taskID, all == "1" || all == "true")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	summary, _ := as.PendingScopeCounts(taskID)
	writeJSON(w, 200, map[string]any{
		"pending": rows,
		"summary": summary,
	})
}

// pendingScopeGlobalList 跨任务列出待授权登记（未删除任务），供全局审批中心与侧边栏红点使用。
// 参数：
//   - ?summary=1：只返回 summary 计数，不查明细行（轻量给 5s 轮询用）
//   - ?all=1：包含已处置记录
//   - ?task_id=123：按任务过滤
//   - ?source=planner|noise|all：按来源过滤（默认 all，Planner 主动申请置顶）
//   - ?limit=200：最多返回行数
func (s *Server) pendingScopeGlobalList(w http.ResponseWriter, r *http.Request) {
	as := s.m.Assets()
	if as == nil {
		writeErr(w, 503, "asset store 未启用")
		return
	}
	q := r.URL.Query()
	var taskID int64
	if raw := strings.TrimSpace(q.Get("task_id")); raw != "" {
		taskID, _ = strconv.ParseInt(raw, 10, 64)
	}
	summary, err := as.PendingScopeCounts(taskID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if q.Get("summary") == "1" || q.Get("summary") == "true" {
		writeJSON(w, 200, map[string]any{"summary": summary})
		return
	}
	includeDecided := q.Get("all") == "1" || q.Get("all") == "true"
	sourceFilter := q.Get("source")
	limit, _ := strconv.Atoi(q.Get("limit"))
	rows, err := as.ListGlobalPendingScope(includeDecided, taskID, sourceFilter, limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"pending": rows,
		"summary": summary,
	})
}

// notifyScopeApproved 在范围批准后写一条任务动态并立刻唤醒该任务的 Planner。
func (s *Server) notifyScopeApproved(taskID int64, items []string, reason string) {
	if taskID <= 0 || len(items) == 0 {
		return
	}
	if as := s.m.Assets(); as != nil {
		_ = as.InsertScopeApprovedActivity(taskID, items, false, reason)
	}
	if t, ok := s.m.Task(strconv.FormatInt(taskID, 10)); ok && t != nil {
		t.Notify()
	}
}

// pendingScopeDecide 处置一条登记：{action: "approve" | "dismiss"}。
//
// 幂等：重复同一个决定返回 200（附当前状态）；与已生效状态冲突返回 409。
func (s *Server) pendingScopeDecide(w http.ResponseWriter, r *http.Request) {
	as := s.m.Assets()
	if as == nil {
		writeErr(w, 503, "asset store 未启用")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid pending scope id")
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	action := strings.ToLower(strings.TrimSpace(body.Action))
	if action != "approve" && action != "dismiss" {
		writeErr(w, 400, "action 必须是 approve 或 dismiss")
		return
	}

	// 先抢占再写范围（db 层的 ApprovePendingScope 在一笔事务里做），
	// 不能先 Get 判状态再写 —— 两个并发请求都能通过那次检查。
	var got db.PendingScope
	if action == "approve" {
		got, err = as.ApprovePendingScope(id)
	} else {
		got, err = as.DismissPendingScope(id)
	}
	if err != nil {
		if errors.Is(err, db.ErrPendingScopeNotPending) {
			// 已经被处置过：同向 → 幂等 200；反向 → 409。
			cur, gerr := as.GetPendingScope(id)
			if gerr != nil {
				if gerr == sql.ErrNoRows {
					writeErr(w, 404, "pending scope not found")
					return
				}
				writeErr(w, 500, gerr.Error())
				return
			}
			want := "dismissed"
			if action == "approve" {
				want = "approved"
			}
			if cur.Status == want {
				writeJSON(w, 200, cur)
				return
			}
			writeErr(w, 409, "该条目已处置为 "+cur.Status+"，不能再改成 "+want)
			return
		}
		if err == sql.ErrNoRows {
			writeErr(w, 404, "pending scope not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	if action == "approve" {
		s.notifyScopeApproved(got.TaskID, []string{got.Value}, got.Reason)
	}
	writeJSON(w, 200, got)
}

// pendingScopeDecideBatch 批量处置待授权范围：
//   - 模式 1：传 ids + action("approve"|"dismiss") 逐条原子处置；
//   - 模式 2：传 source="noise" + action="dismiss"（可选 task_id）一键驳回自动 /24 噪音。
func (s *Server) pendingScopeDecideBatch(w http.ResponseWriter, r *http.Request) {
	as := s.m.Assets()
	if as == nil {
		writeErr(w, 503, "asset store 未启用")
		return
	}
	var body struct {
		IDs    []int64 `json:"ids"`
		Action string  `json:"action"`
		Source string  `json:"source"`
		TaskID int64   `json:"task_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	action := strings.ToLower(strings.TrimSpace(body.Action))
	if action != "approve" && action != "dismiss" {
		writeErr(w, 400, "action 必须是 approve 或 dismiss")
		return
	}
	src := strings.ToLower(strings.TrimSpace(body.Source))
	if (src == "noise" || src == "auto_noise") && len(body.IDs) == 0 {
		if action != "dismiss" {
			writeErr(w, 400, "自动拦截网段只允许批量驳回，不能一键批量批准")
			return
		}
		n, err := as.DismissNoisePendingScope(body.TaskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"updated": n, "skipped": 0})
		return
	}
	if len(body.IDs) == 0 {
		writeErr(w, 400, "ids 不能为空")
		return
	}

	var updated, skipped int
	approvedByTask := map[int64][]string{}
	seen := map[int64]bool{}
	for _, id := range body.IDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		var (
			got db.PendingScope
			err error
		)
		if action == "approve" {
			got, err = as.ApprovePendingScope(id)
		} else {
			got, err = as.DismissPendingScope(id)
		}
		if err != nil {
			if errors.Is(err, db.ErrPendingScopeNotPending) || err == sql.ErrNoRows {
				skipped++
				continue
			}
			writeErr(w, 500, err.Error())
			return
		}
		updated++
		if action == "approve" {
			approvedByTask[got.TaskID] = append(approvedByTask[got.TaskID], got.Value)
		}
	}
	for taskID, items := range approvedByTask {
		s.notifyScopeApproved(taskID, items, "批量人工批准")
	}
	writeJSON(w, 200, map[string]any{"updated": updated, "skipped": skipped})
}
