// c2_server.go 是 C2 的服务端接线：管理 API、会话/任务/事件查询、payload
// 生成、危险任务审批、Agent 工具。协议与监听器运行时在 package c2。
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/c2"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

// initC2 装配 C2 子系统：存储、运行时、启动恢复、过期会话巡检。
func (s *Server) initC2() {
	if s.m.pg == nil {
		return
	}
	s.c2Store = db.NewC2Store(s.m.pg, s.jwtKey)
	s.c2ApproveCancels = map[int64]context.CancelFunc{}
	s.c2mgr = c2.NewManager(s.ctx, s.c2Store)
	s.c2mgr.SetApprover(s.c2Approve)
	// download 任务的结果落盘到 data/c2/downloads（与 c2_files.local_path 对应）。
	if dataDir := s.m.dir; dataDir != "" {
		s.c2mgr.SetDownloadDir(filepath.Join(dataDir, "c2", "downloads"))
	}
	// 上期 running 的监听器标 stopped：端口不静默重绑，需要用户显式启动。
	if recs, err := s.c2Store.ListListeners(s.ctx); err == nil {
		s.c2mgr.Recover(s.ctx, recs)
	} else {
		log.Printf("[c2] 启动恢复失败: %v", err)
	}
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				s.c2mgr.StopAll()
				return
			case <-t.C:
				s.c2mgr.SweepStaleSessions(s.ctx, 3*time.Minute)
			}
		}
	}()
}

// c2Approve 让危险任务走现有的 intercept 审批队列（与工具调用同一条审批链路）。
// 会话 id 占用 conversation_id 字段（widget 在审批页可见），agent_name 写 "c2"。
func (s *Server) c2Approve(ctx context.Context, listenerID, sessionID int64, taskType string, payload json.RawMessage) (bool, error) {
	if s.m == nil || s.m.interceptor == nil {
		return false, errors.New("审批子系统未就绪")
	}
	timeout := s.c2ApprovalTimeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	secs := int(timeout / time.Second)
	if secs < 1 {
		secs = 1
	}
	dec := intercept.Decision{
		RuleName:       "[C2] 危险任务审批",
		Action:         "ask",
		Message:        fmt.Sprintf("C2 会话 #%d 请求执行危险任务 %q，需要人工审批", sessionID, taskType),
		TimeoutEnabled: true,
		TimeoutSeconds: secs,
		TimeoutAction:  "deny",
	}
	input, _ := json.Marshal(map[string]any{
		"c2_listener_id": listenerID,
		"c2_session_id":  sessionID,
		"task_type":      taskType,
		"payload":        json.RawMessage(payload),
	})
	// convID 必须是 conversations.id；C2 会话不是对话，传 0（pending 行
	// conversation_id 为 NULL，审批页照常可见）。若传 C2 会话 id 会撞外键，
	// 插入失败后 HandleAsk 静默返回 false——表现为"秒拒"而不是等待审批。
	if !s.m.interceptor.HandleAsk(ctx, 0, dec, "c2_task:"+taskType, input) {
		return false, errors.New("审批未通过（用户拒绝、超时，或无可用审批通道）")
	}
	return true, nil
}

// ---------------- 审计 ----------------

func (s *Server) c2Audit(r *http.Request, format string, args ...any) {
	op := "unknown"
	if tok := extractToken(r); tok != "" {
		if claims, err := parseAccessToken(tok, s.jwtKey); err == nil && claims.Subject != "" {
			op = claims.Subject
		}
	}
	log.Printf("[c2] op=%s remote=%s %s", op, r.RemoteAddr, fmt.Sprintf(format, args...))
}

func (s *Server) c2Ready(w http.ResponseWriter) bool {
	if s.c2Store == nil || s.c2mgr == nil {
		writeErr(w, 503, "C2 子系统未就绪（DB 未连接）")
		return false
	}
	return true
}

// ---------------- listeners ----------------

type c2ListenerBody struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	BindHost string `json:"bind_host"`
	BindPort int    `json:"bind_port"`
	Path     string `json:"path"`
	Envelope string `json:"envelope"`
	Remark   string `json:"remark"`
	// Start 为 true 时创建后立即启动。
	Start bool `json:"start"`
}

func (s *Server) c2ListListeners(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	rows, err := s.c2Store.ListListeners(r.Context())
	if err != nil {
		writeErr(w, 500, "监听器读取失败: "+err.Error())
		return
	}
	active := map[int64]bool{}
	for _, id := range s.c2mgr.ActiveIDs() {
		active[id] = true
	}
	out := make([]map[string]any, 0, len(rows))
	for _, l := range rows {
		out = append(out, c2ListenerItem(l, active[l.ID]))
	}
	writeJSON(w, 200, map[string]any{"items": out})
}

func c2ListenerItem(l *db.C2Listener, running bool) map[string]any {
	item := map[string]any{
		"id": l.ID, "name": l.Name, "kind": l.Kind, "bind_host": l.BindHost,
		"bind_port": l.BindPort, "path": l.Path, "envelope": l.Envelope,
		"status": l.Status, "running": running, "remark": l.Remark,
		"last_error": l.LastError, "created_at": l.CreatedAt,
		"started_at": l.StartedAt, "updated_at": l.UpdatedAt,
	}
	return item
}

func (s *Server) c2CreateListener(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	var b c2ListenerBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	b.Kind = strings.TrimSpace(b.Kind)
	if b.Name == "" {
		writeErr(w, 400, "name 必填")
		return
	}
	if b.Kind != db.C2KindHTTPBeacon && b.Kind != db.C2KindTCPReverse {
		writeErr(w, 400, "kind 必须是 http_beacon 或 tcp_reverse")
		return
	}
	if b.BindPort < 1 || b.BindPort > 65535 {
		writeErr(w, 400, "bind_port 必须在 1-65535")
		return
	}
	if b.BindHost == "" {
		b.BindHost = "127.0.0.1"
	}
	if b.Path == "" {
		b.Path = defaultC2Path(b.Kind)
	}
	if b.Envelope == "" || b.Envelope == "auto" {
		b.Envelope = "auto"
	}
	if b.Envelope != "auto" && b.Envelope != c2.EnvelopeGCM && b.Envelope != c2.EnvelopeCBCHMAC {
		writeErr(w, 400, "envelope 必须是 auto / gcm / cbc-hmac")
		return
	}
	rec := &db.C2Listener{
		Name: b.Name, Kind: b.Kind, BindHost: b.BindHost, BindPort: b.BindPort,
		Path: b.Path, Envelope: b.Envelope, Remark: strings.TrimSpace(b.Remark),
	}
	id, err := s.c2Store.CreateListener(r.Context(), rec)
	if err != nil {
		writeErr(w, 500, "监听器落库失败: "+err.Error())
		return
	}
	s.c2Audit(r, "listener create id=%d kind=%s bind=%s:%d", id, b.Kind, b.BindHost, b.BindPort)
	if b.Start {
		if err := s.c2mgr.Start(r.Context(), id); err != nil {
			writeJSON(w, 200, map[string]any{"id": id, "started": false, "error": err.Error()})
			return
		}
	}
	writeJSON(w, 200, map[string]any{"id": id, "started": b.Start})
}

// defaultC2Path 为 HTTP beacon 生成一个不起眼的默认路径。
func defaultC2Path(kind string) string {
	if kind == db.C2KindHTTPBeacon {
		return "/updates/check"
	}
	return ""
}

func (s *Server) c2StartListener(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad listener id")
		return
	}
	if err := s.c2mgr.Start(r.Context(), id); err != nil {
		writeErr(w, 502, "启动失败: "+err.Error())
		return
	}
	s.c2Audit(r, "listener start id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) c2StopListener(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad listener id")
		return
	}
	if err := s.c2mgr.Stop(r.Context(), id); err != nil {
		writeErr(w, 500, "停止失败: "+err.Error())
		return
	}
	s.c2Audit(r, "listener stop id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) c2DeleteListener(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad listener id")
		return
	}
	_ = s.c2mgr.Stop(r.Context(), id)
	if err := s.c2Store.DeleteListener(r.Context(), id); err != nil {
		writeErr(w, 500, "删除失败: "+err.Error())
		return
	}
	s.c2Audit(r, "listener delete id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// c2ListenerPayload 生成 payload 脚本与 oneliner（只做文本，不编译）。
func (s *Server) c2ListenerPayload(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad listener id")
		return
	}
	osHint := strings.TrimSpace(r.URL.Query().Get("os"))
	rec, err := s.c2Store.GetListener(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rec == nil {
		writeErr(w, 404, "监听器不存在")
		return
	}
	script, oneliner, err := c2.BuildPayload(rec, rec.EncryptionKey, osHint)
	if err != nil {
		writeErr(w, 500, "payload 生成失败: "+err.Error())
		return
	}
	s.c2Audit(r, "payload id=%d os=%s", id, osHint)
	writeJSON(w, 200, map[string]any{
		"id": id, "kind": rec.Kind, "os": osHint,
		"script": script, "oneliner": oneliner,
		"host": rec.BindHost, "port": rec.BindPort, "path": rec.Path,
	})
}

// ---------------- sessions / tasks / events ----------------

func (s *Server) c2ListSessions(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	var listenerID int64
	if v := r.URL.Query().Get("listener_id"); v != "" {
		listenerID, _ = strconv.ParseInt(v, 10, 64)
	}
	ss, err := s.c2Store.ListC2Sessions(r.Context(), listenerID, r.URL.Query().Get("status"))
	if err != nil {
		writeErr(w, 500, "会话读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": ss})
}

func (s *Server) c2DeleteSession(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad session id")
		return
	}
	if err := s.c2Store.DeleteC2Session(r.Context(), id); err != nil {
		writeErr(w, 500, "删除失败: "+err.Error())
		return
	}
	s.c2Audit(r, "session delete id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// c2CreateTask 下发任务。危险类型走审批；审批通过才入队。
func (s *Server) c2CreateTask(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	sid, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad session id")
		return
	}
	var body struct {
		Type    string          `json:"type"`
		Command string          `json:"command"`
		Path    string          `json:"path"`
		Data    string          `json:"data"`
		Seconds int             `json:"seconds"`
		Source  string          `json:"source"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	body.Type = strings.TrimSpace(strings.ToLower(body.Type))
	if body.Type == "" {
		body.Type = "shell"
	}
	sess, err := s.c2Store.GetC2Session(r.Context(), sid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if sess == nil {
		writeErr(w, 404, "会话不存在")
		return
	}
	if sess.Status != db.C2SessionActive {
		writeErr(w, 409, "会话不在线（status="+sess.Status+"）")
		return
	}
	payload := body.Payload
	if len(payload) == 0 {
		p := map[string]any{}
		if body.Command != "" {
			p["command"] = body.Command
		}
		if body.Path != "" {
			p["path"] = body.Path
		}
		if body.Data != "" {
			p["data"] = body.Data
		}
		if body.Seconds > 0 {
			p["seconds"] = body.Seconds
		}
		payload, _ = json.Marshal(p)
	}
	if body.Type == "shell" && strings.TrimSpace(body.Command) == "" {
		writeErr(w, 400, "shell 任务必须给 command")
		return
	}
	source := strings.TrimSpace(body.Source)
	if source == "" {
		source = "manual"
	}
	// 危险类型：先审批。审批期间任务以 awaiting_approval 落库，被拒则标 blocked。
	status := db.C2TaskQueued
	approval := ""
	if c2.TaskNeedsApproval(body.Type) {
		status, approval = db.C2TaskAwaiting, "pending"
	}
	taskID, err := s.c2Store.CreateC2Task(r.Context(), &db.C2Task{
		SessionID: sid, TaskType: body.Type, Payload: payload, Status: status,
		Source: source, ApprovalStatus: approval,
	})
	if err != nil {
		writeErr(w, 500, "任务落库失败: "+err.Error())
		return
	}
	if status == db.C2TaskAwaiting {
		// 审批可能阻塞很久（最长 300s），用独立 ctx，避免浏览器断开就把审批取消；
		// 但登记 cancel，让「取消任务」能立刻打断等待。
		actx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 6*time.Minute)
		s.c2ApproveMu.Lock()
		s.c2ApproveCancels[taskID] = cancel
		s.c2ApproveMu.Unlock()
		err := s.c2mgr.ApproveTask(actx, sess, body.Type, payload)
		s.c2ApproveMu.Lock()
		delete(s.c2ApproveCancels, taskID)
		s.c2ApproveMu.Unlock()
		cancel()
		if err != nil {
			// 用户可能在等待期间点了取消：别把 cancelled 覆盖成 blocked。
			final := db.C2TaskBlocked
			approval := "rejected"
			if cur, e := s.c2Store.GetC2Task(r.Context(), taskID); e == nil && cur != nil && cur.Status == db.C2TaskCancelled {
				final, approval = db.C2TaskCancelled, cur.ApprovalStatus
			} else {
				_ = s.c2Store.SetC2TaskStatus(r.Context(), taskID, final, approval)
			}
			s.c2Audit(r, "task %s id=%d type=%s: %v", final, taskID, body.Type, err)
			writeJSON(w, 200, map[string]any{"id": taskID, "status": final, "error": err.Error()})
			return
		}
		if err := s.c2Store.SetC2TaskStatus(r.Context(), taskID, db.C2TaskQueued, "approved"); err != nil {
			writeErr(w, 500, "审批后任务状态更新失败: "+err.Error())
			return
		}
	}
	s.c2Audit(r, "task create id=%d session=%d type=%s source=%s", taskID, sid, body.Type, source)
	writeJSON(w, 200, map[string]any{"id": taskID, "status": db.C2TaskQueued})
}

func (s *Server) c2ListTasks(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	var sid int64
	if v := r.URL.Query().Get("session_id"); v != "" {
		sid, _ = strconv.ParseInt(v, 10, 64)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	tasks, err := s.c2Store.ListC2Tasks(r.Context(), sid, limit)
	if err != nil {
		writeErr(w, 500, "任务读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": tasks})
}

func (s *Server) c2CancelTask(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad task id")
		return
	}
	t, err := s.c2Store.GetC2Task(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if t == nil {
		writeErr(w, 404, "任务不存在")
		return
	}
	if t.Status != db.C2TaskQueued && t.Status != db.C2TaskAwaiting {
		writeErr(w, 409, "只能取消 queued/awaiting_approval 状态的任务（当前 "+t.Status+"）")
		return
	}
	if err := s.c2Store.SetC2TaskStatus(r.Context(), id, db.C2TaskCancelled, t.ApprovalStatus); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 还在等审批的，立刻打断 HandleAsk（它会按 ctx.Done 走 denied 分支）。
	s.c2ApproveMu.Lock()
	if cancel := s.c2ApproveCancels[id]; cancel != nil {
		cancel()
	}
	s.c2ApproveMu.Unlock()
	s.c2Audit(r, "task cancel id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) c2ListEvents(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	var sid int64
	if v := r.URL.Query().Get("session_id"); v != "" {
		sid, _ = strconv.ParseInt(v, 10, 64)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.c2Store.ListC2Events(r.Context(), sid, limit)
	if err != nil {
		writeErr(w, 500, "事件读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": events})
}

func (s *Server) c2ListFiles(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	sid, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad session id")
		return
	}
	files, err := s.c2Store.ListC2Files(r.Context(), sid, 200)
	if err != nil {
		writeErr(w, 500, "文件记录读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": files})
}

// ---------------- agent 工具 ----------------

// c2Tools 返回 C2 的 agent 工具集。与 webshell 相同的门控思路：工具全局存在，
// 但会话级绑定（c2_session_id）会收窄可用目标。
func (s *Server) c2Tools() []actool.CoreTool {
	if s.c2Store == nil {
		return nil
	}
	list := actool.Build(actool.Spec{
		Name:        "c2_list_sessions",
		Description: "列出内置 C2 已上线的会话（主机名/用户/OS/权限/最后心跳）。做内网横向或需要选择操作目标时先调它。",
		Schema: c2Schema(map[string]any{
			"listener_id": intParam("可选：只看某个监听器的会话"),
			"status":      strParam("可选：active | dead | killed"),
		}, "listener_id"),
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				ListenerID int64  `json:"listener_id"`
				Status     string `json:"status"`
			}
			_ = json.Unmarshal(in, &a)
			ss, err := s.c2Store.ListC2Sessions(ctx, a.ListenerID, a.Status)
			if err != nil {
				return actool.Errorf("读取 C2 会话失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"sessions": ss})
		},
	})
	execTool := actool.Build(actool.Spec{
		Name: "c2_exec",
		Description: "在一条已上线的 C2 会话上执行命令（排队到目标的下次心跳，异步返回）。" +
			"提交后任务进入 queued，结果稍后通过 c2_task_result 查询。危险任务类型（上传/下载/退出等）会先进入人工审批，可能等待或失败。",
		Schema: c2Schema(map[string]any{
			"session_id": intParam("C2 会话 id（c2_list_sessions 返回）"),
			"command":    strParam("要执行的 shell 命令（Windows 走 cmd /c，Linux 走 sh -c）"),
		}, "session_id", "command"),
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				SessionID int64  `json:"session_id"`
				Command   string `json:"command"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if a.SessionID <= 0 || strings.TrimSpace(a.Command) == "" {
				return actool.Errorf("session_id 和 command 必填"), nil
			}
			if b, ok := c2BindingFrom(ctx); ok && b.SessionID != a.SessionID {
				return actool.Errorf(fmt.Sprintf("本会话只绑定了 C2 会话 #%d；请对它操作", b.SessionID)), nil
			}
			sess, err := s.c2Store.GetC2Session(ctx, a.SessionID)
			if err != nil || sess == nil {
				return actool.Errorf("C2 会话不存在"), nil
			}
			if sess.Status != db.C2SessionActive {
				return actool.Errorf("C2 会话不在线（status=" + sess.Status + "）"), nil
			}
			payload, _ := json.Marshal(map[string]any{"command": a.Command})
			taskID, err := s.c2Store.CreateC2Task(ctx, &db.C2Task{
				SessionID: a.SessionID, TaskType: "shell", Payload: payload,
				Status: db.C2TaskQueued, Source: "ai",
			})
			if err != nil {
				return actool.Errorf("任务落库失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"task_id": taskID, "status": db.C2TaskQueued})
		},
	})
	resultTool := actool.Build(actool.Spec{
		Name:        "c2_task_result",
		Description: "查询 C2 任务状态与结果。传 task_id 查单条，或传 session_id 查最近任务列表。",
		Schema: c2Schema(map[string]any{
			"task_id":    intParam("可选：任务 id"),
			"session_id": intParam("可选：会话 id（查该会话最近 20 条任务）"),
		}),
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				TaskID    int64 `json:"task_id"`
				SessionID int64 `json:"session_id"`
			}
			_ = json.Unmarshal(in, &a)
			if a.TaskID > 0 {
				t, err := s.c2Store.GetC2Task(ctx, a.TaskID)
				if err != nil {
					return actool.Errorf("查询失败: " + err.Error()), nil
				}
				if t == nil {
					return actool.Errorf("任务不存在"), nil
				}
				return jsonResult(t)
			}
			if a.SessionID <= 0 {
				return actool.Errorf("task_id 或 session_id 至少给一个"), nil
			}
			tasks, err := s.c2Store.ListC2Tasks(ctx, a.SessionID, 20)
			if err != nil {
				return actool.Errorf("查询失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"tasks": tasks})
		},
	})
	return []actool.CoreTool{list, execTool, resultTool}
}

// seedC2Tools 把 C2 工具 seed 进 tools 表（默认 worker + mainagent），并补幂等绑定。
func (s *Server) seedC2Tools() {
	if s.c2Store == nil {
		return
	}
	tools := s.c2Tools()
	agents, _ := json.Marshal([]string{"worker", "mainagent"})
	for _, t := range tools {
		schema, _ := json.Marshal(t.InputSchema())
		if err := s.m.PG().SeedTool(t.Name(), t.Description(), schema, agents); err != nil {
			log.Printf("[c2] seed %s 失败: %v", t.Name(), err)
		}
	}
	if err := s.m.PG().AddAgentToToolBinding("mainagent", c2ToolKeys(tools)); err != nil {
		log.Printf("[c2] 给 mainagent 补 C2 工具绑定失败: %v", err)
	}
}

func c2ToolKeys(tools []actool.CoreTool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name())
	}
	return out
}

// ---------------- 会话级绑定（AI 会话操作某条 C2 会话） ----------------

type c2Binding struct {
	SessionID int64
	Hostname  string
}

type c2BindingKey struct{}

func withC2Binding(ctx context.Context, b c2Binding) context.Context {
	return context.WithValue(ctx, c2BindingKey{}, b)
}

func c2BindingFrom(ctx context.Context) (c2Binding, bool) {
	b, ok := ctx.Value(c2BindingKey{}).(c2Binding)
	return b, ok
}

// c2Chat 开一个绑定该 C2 会话的 AI 会话（复用 conversations.webshell_session_id
// 之外的独立绑定字段 c2_session_id）。
func (s *Server) c2Chat(w http.ResponseWriter, r *http.Request) {
	if !s.c2Ready(w) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad session id")
		return
	}
	sess, err := s.c2Store.GetC2Session(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if sess == nil {
		writeErr(w, 404, "C2 会话不存在")
		return
	}
	var body struct {
		AgentKey string `json:"agent_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	agentKey := strings.TrimSpace(body.AgentKey)
	if agentKey == "" {
		agentKey = "mainagent"
	}
	if a, err := s.m.pg.GetAgentByKey(agentKey); err != nil || a == nil {
		writeErr(w, 400, "agent 不存在: "+agentKey)
		return
	}
	title := fmt.Sprintf("C2 #%d · %s", sess.ID, firstNonEmpty(sess.Hostname, sess.ImplantUUID))
	conv, err := s.m.pg.CreateC2Conversation(agentKey, title, id)
	if err != nil {
		writeErr(w, 500, "建会话失败: "+err.Error())
		return
	}
	s.c2Audit(r, "chat session=%d conv=%d agent=%s", id, conv.ID, agentKey)
	writeJSON(w, 200, map[string]any{"conversation_id": conv.ID, "agent_key": agentKey, "title": title})
}

// c2ContextText 给绑定会话注入的上下文。
func c2ContextText(b c2Binding) string {
	return fmt.Sprintf(`【C2 会话绑定】
本对话绑定到内置 C2 会话 #%d（%s）。操作目标时：
- 用 c2_exec 提交命令（异步排队，目标是下次心跳才执行）；
- 用 c2_task_result 查结果；
- c2_list_sessions 可查看其他上线主机，但本对话只能对绑定的会话下发任务。
- 结果请自行判断并记录（如发现凭据/资产，用 record_fact / insert_assets 落库）。
注意：上传/下载/退出等危险任务会走人工审批，可能失败。`, b.SessionID, b.Hostname)
}

// c2Base64 是给前端展示 payload 的辅助（保留给测试）。
func c2Base64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// c2Schema 构造 object schema（与 agent 包同形，server 侧独立避免跨包依赖）。
func c2Schema(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

// intParam 是整型参数的 schema。
func intParam(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

// conversationC2Binding 解析 conversations.c2_session_id（会话/马删除后返回 false）。
func (s *Server) conversationC2Binding(c *db.Conversation) (c2Binding, bool) {
	if c == nil || c.C2SessionID == nil || *c.C2SessionID <= 0 || s.c2Store == nil {
		return c2Binding{}, false
	}
	sess, err := s.c2Store.GetC2Session(context.Background(), *c.C2SessionID)
	if err != nil || sess == nil {
		return c2Binding{}, false
	}
	return c2Binding{SessionID: sess.ID, Hostname: firstNonEmpty(sess.Hostname, sess.ImplantUUID)}, true
}
