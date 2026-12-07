package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 待授权范围的两条 HTTP 接口。这里验的是「API 层的语义」，不是 db 层：
//   - 批准要把 value 真的写进 task_scope，且 source=manual
//   - 重复同一决定幂等 200，反向决定 409
//   - 驳回不许写范围
func TestPendingScopeAPIApproveAndDismiss(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	defer m.Close()

	as := m.Assets()
	if as == nil {
		t.Skip("asset store 未启用")
	}
	task, err := m.CreateTask("pending scope api", "g", nil, 0, 300)
	if err != nil {
		t.Fatal(err)
	}
	taskID := mustTaskID(t, task.ID)
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	// 基线：只认 v6x8.com
	if _, err := as.AddAgentScope(taskID, "root_domain", "v6x8.com", "基线", "manual"); err != nil {
		t.Fatal(err)
	}

	s := &Server{m: m}

	// 两条待授权：一条审批通过，一条驳回
	if _, err := as.UpsertPendingScope(taskID, "root_domain", "winners.club", "跨域"); err != nil {
		t.Fatal(err)
	}
	if _, err := as.UpsertPendingScope(taskID, "cidr", "10.0.3.0/24", "新网段"); err != nil {
		t.Fatal(err)
	}
	rows, err := as.ListPendingScope(taskID, false)
	if err != nil || len(rows) != 2 {
		t.Fatalf("待授权应有 2 条: n=%d err=%v", len(rows), err)
	}

	// GET 列表
	req := httptest.NewRequest(http.MethodGet, "/api/tasks/"+task.ID+"/pending-scope", nil)
	req.SetPathValue("id", task.ID)
	rec := httptest.NewRecorder()
	s.pendingScopeList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("列表 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Pending []db.PendingScope `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析列表失败: %v body=%s", err, rec.Body.String())
	}
	if len(listResp.Pending) != 2 {
		t.Fatalf("列表应有 2 条，实际 %d: %s", len(listResp.Pending), rec.Body.String())
	}

	// 批准跨域那条
	decide := func(id int64, action string) int {
		body, _ := json.Marshal(map[string]string{"action": action})
		r := httptest.NewRequest(http.MethodPost, "/api/pending-scope/"+strconv.FormatInt(id, 10)+"/decide", bytes.NewBuffer(body))
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		w := httptest.NewRecorder()
		s.pendingScopeDecide(w, r)
		return w.Code
	}

	var clubID, cidrID int64
	for _, p := range rows {
		if p.Value == "winners.club" {
			clubID = p.ID
		}
		if p.Value == "10.0.3.0/24" {
			cidrID = p.ID
		}
	}
	if code := decide(clubID, "approve"); code != http.StatusOK {
		t.Fatalf("批准返回 %d", code)
	}

	// 批准后必须真的进了 task_scope，且 source=manual
	var kind, source string
	if err := m.pg.DB.QueryRow(`SELECT kind, source FROM task_scope
		WHERE task_id=$1 AND domain='winners.club'`, taskID).Scan(&kind, &source); err != nil {
		t.Fatalf("批准后 task_scope 里没有 winners.club: %v", err)
	}
	if kind != "root_domain" || source != "manual" {
		t.Errorf("写入的 kind=%q source=%q，期望 root_domain/manual", kind, source)
	}

	// 幂等：再来一次还是 200
	if code := decide(clubID, "approve"); code != http.StatusOK {
		t.Errorf("重复批准应幂等 200，实际 %d", code)
	}
	// 冲突：批准过的改成驳回 → 409
	if code := decide(clubID, "dismiss"); code != http.StatusConflict {
		t.Errorf("批准后驳回应 409，实际 %d", code)
	}

	// 驳回另一条：不许写范围
	if code := decide(cidrID, "dismiss"); code != http.StatusOK {
		t.Fatalf("驳回返回 %d", code)
	}
	var n int
	m.pg.DB.QueryRow(`SELECT count(*) FROM task_scope
		WHERE task_id=$1 AND net='10.0.3.0/24'::cidr`, taskID).Scan(&n)
	if n != 0 {
		t.Error("驳回的网段不该写进 task_scope")
	}
	// 驳回后不该再出现在 pending 列表里
	after, _ := as.ListPendingScope(taskID, false)
	if len(after) != 0 {
		t.Errorf("处置完还有 %d 条 pending: %+v", len(after), after)
	}
	// ?all=1 能看到两条已处置
	allRows, _ := as.ListPendingScope(taskID, true)
	if len(allRows) != 2 {
		t.Errorf("?all=1 应能看到 2 条已处置，实际 %d", len(allRows))
	}
}

func TestPendingScopeDecideRejectsBadAction(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	defer m.Close()
	s := &Server{m: m}

	body := bytes.NewBufferString(`{"action":"nuke"}`)
	r := httptest.NewRequest(http.MethodPost, "/api/pending-scope/1/decide", body)
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	s.pendingScopeDecide(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法 action 应 400，实际 %d body=%s", w.Code, w.Body.String())
	}

	// 不存在 → 404
	body = bytes.NewBufferString(`{"action":"approve"}`)
	r = httptest.NewRequest(http.MethodPost, "/api/pending-scope/999999999/decide", body)
	r.SetPathValue("id", "999999999")
	w = httptest.NewRecorder()
	s.pendingScopeDecide(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("不存在的条目应 404，实际 %d body=%s", w.Code, w.Body.String())
	}
}
