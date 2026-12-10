package server

// webshell.go 是「WebShell 管理」的服务端：人工把一条 HTTP 马登记成平台管理的立足点会话。
//
// 复用既有 sessions 域，本文件只补管理面与"AI 会话绑定"：
//   - 列表：sessions 里 kind=http_* 的行（带非密连接模型列，绝不回传 secret）；
//   - 新建：**先按连接模型装好传输再探针**（GET / 双字段马用默认 POST 探会误报不可达）→
//     落库（口令进加密 secret，连接模型进明文列）→ 注册表；失败如实报错，不伪造登记；
//   - 编辑 / 删除 / 测试连接；
//   - 执行与文件操作沿用既有 /api/sessions/{id}/exec|list|read|write|probe（前端直接调）；
//   - 「用 AI 对话操作」：建一个绑定了该马的会话（conversations.webshell_session_id），
//     该会话的 agent 才能在 webshell 工具上被放行（见 webShellBinding 门控）。
//
// 边界：人工登记的马不挂任务（created_by_task=0），因此不出现在任务会话面板里。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/session"
)

// webshellAudit 与 auditIntranet 同构，前缀 [webshell]（人工操作留痕；不含口令）。
func (s *Server) webshellAudit(r *http.Request, format string, args ...any) {
	op := "unknown"
	if tok := extractToken(r); tok != "" {
		if claims, err := parseAccessToken(tok, s.jwtKey); err == nil && claims.Subject != "" {
			op = claims.Subject
		}
	}
	log.Printf("[webshell] op=%s remote=%s %s", op, r.RemoteAddr, fmt.Sprintf(format, args...))
}

// isWebShellKind 判断一条会话是不是 HTTP 马（http_php/http_phpcmd/http_jsp/http_aspx/...enc）。
func isWebShellKind(kind string) bool { return strings.HasPrefix(kind, "http_") }

// firstNonEmpty 取第一个非空串（编辑时"没传 = 保持原值"的字段合并）。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// webshellItem 是 WebShell 页的行投影：在既有 sessionItem 之上补非密连接模型。
func webshellItem(rec *db.SessionRecord) map[string]any {
	item := sessionItem(rec)
	item["name"] = rec.Name
	item["remark"] = rec.Remark
	item["method"] = rec.Method
	item["cmd_param"] = rec.CmdParam
	item["encoding"] = rec.Encoding
	item["target_os"] = rec.TargetOS
	return item
}

type webshellBody struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Password string `json:"password"`
	Lang     string `json:"lang"`
	Method   string `json:"method"`
	CmdParam string `json:"cmd_param"`
	Encoding string `json:"encoding"`
	TargetOS string `json:"target_os"`
	Remark   string `json:"remark"`
	EncKey   string `json:"enc_key"`
	TaskID   int64  `json:"task_id"` // 可选：把人工登记的马关联到某个任务（0=全局）
}

// webshellPatch 是 PATCH 的部分更新体：指针非 nil 才覆盖，省略即保留原值。
// 表单页会发全量字段，但这层语义仍然必要——脚本/面板只改一个字段时，不能把
// remark、target_os 这些没出现在请求里的列顺手抹成空。
type webshellPatch struct {
	Name     *string `json:"name"`
	URL      *string `json:"url"`
	Password *string `json:"password"`
	Lang     *string `json:"lang"`
	Method   *string `json:"method"`
	CmdParam *string `json:"cmd_param"`
	Encoding *string `json:"encoding"`
	TargetOS *string `json:"target_os"`
	Remark   *string `json:"remark"`
	EncKey   *string `json:"enc_key"`
	TaskID   *int64  `json:"task_id"` // 显式传 0 = 解除任务关联
}

// probeOptions 把请求里的连接模型转成探测选项。
func (b webshellBody) probeOptions() session.ProbeOptions {
	return session.ProbeOptions{Method: b.Method, CmdParam: b.CmdParam, Encoding: b.Encoding, TargetOS: b.TargetOS}
}

// probeShell 按请求参数探测一条马（加密马走 ProbeEnc；其余先装传输再探）。
func probeShell(ctx context.Context, b webshellBody) (*session.HTTPShell, session.ProbeInfo, error) {
	lang := strings.ToLower(strings.TrimSpace(b.Lang))
	if lang == "phpenc" || lang == "jspenc" {
		key := strings.TrimSpace(b.EncKey)
		if key == "" {
			key = strings.TrimSpace(b.Password) // 加密马的密钥常被放进 password 字段
		}
		if key == "" {
			return nil, session.ProbeInfo{}, fmt.Errorf("加密马需要密钥（enc_key）")
		}
		return session.ProbeEnc(ctx, b.URL, lang, key)
	}
	return session.ProbeWithOptions(ctx, b.URL, b.Password, lang, b.probeOptions())
}

// GET /api/webshell — WebShell 台账（只列 HTTP 马）。
func (s *Server) webshellList(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	recs, err := s.sessStore.List(r.Context(), "")
	if err != nil {
		writeErr(w, 500, "WebShell 台账读取失败: "+err.Error())
		return
	}
	// 任务标题/目标：created_by_task 关联的任务在内存管理器里，一次遍历成表，
	// 避免每行一次查询。人工登记的马（task=0）没有这一项。
	taskGoals := map[string]string{}
	taskNames := map[string]string{}
	if s.m != nil {
		for _, t := range s.m.List() {
			label := strings.TrimSpace(t.Goal)
			if label == "" {
				label = strings.TrimSpace(t.Name)
			}
			// 破甲段绝不能出现在台账展示字段里（买家看到等于把内部策略暴露）。
			label = goalForDisplay(label, 80)
			taskGoals[t.ID] = label
			if n := strings.TrimSpace(t.Name); n != "" {
				taskNames[t.ID] = n
			}
		}
	}
	items := []map[string]any{}
	for _, rec := range recs {
		if isWebShellKind(rec.Kind) {
			item := webshellItem(rec)
			if rec.CreatedByTask > 0 {
				key := strconv.FormatInt(rec.CreatedByTask, 10)
				if n, ok := taskNames[key]; ok {
					item["task_name"] = n // 台账分组用任务名称（不含目标里的敏感内容）
				}
				if g, ok := taskGoals[key]; ok && g != "" {
					item["task_goal"] = g
				}
			}
			items = append(items, item)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// POST /api/webshell — 新建：探针 → 落库 → 注册表。
func (s *Server) webshellCreate(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	var b webshellBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	b.URL = strings.TrimSpace(b.URL)
	if b.URL == "" {
		writeErr(w, 400, "url 必填")
		return
	}
	if b.TaskID > 0 {
		if _, ok := s.m.Task(strconv.FormatInt(b.TaskID, 10)); !ok {
			writeErr(w, 400, fmt.Sprintf("关联任务 #%d 不存在", b.TaskID))
			return
		}
	}
	// 先按连接模型装好传输再探针（GET 马/双字段马用默认 POST 单字段探会误报不可达），
	// 探针预算放宽到 6 倍单次超时：auto 判型最多要顺序试三种马型。
	ctx, cancel := context.WithTimeout(r.Context(), sessionProbeTimeout*6)
	defer cancel()
	// RoE 范围校验：和 agent 的 register_session 走同一条（strict 拦、warn 放行并回告警）。
	// 驳回发生在探针之前 —— 越界目标连探测包都不该发出。
	var roeWarn string
	if b.TaskID > 0 {
		ctx = agent.WithRunInfo(ctx, agent.RunInfo{TaskID: b.TaskID})
		warn, roeErr := s.sessionRoECheck(ctx, b.URL)
		if roeErr != nil {
			s.webshellAudit(r, "create url=%s BLOCKED(roe): %v", b.URL, roeErr)
			writeErr(w, 403, roeErr.Error())
			return
		}
		roeWarn = warn
	}
	sh, info, err := probeShell(ctx, b)
	if err != nil {
		s.webshellAudit(r, "create url=%s FAILED: %v", b.URL, err)
		writeErr(w, 502, "探测失败（未登记）："+err.Error())
		return
	}
	secret, _ := json.Marshal(sh.Secret())
	rec := &db.SessionRecord{
		Kind: info.Kind, URL: b.URL, Secret: secret, Lang: info.Lang,
		Name: strings.TrimSpace(b.Name), Remark: strings.TrimSpace(b.Remark),
		Method: b.Method, CmdParam: b.CmdParam, Encoding: b.Encoding, TargetOS: b.TargetOS,
		Status: db.SessionAlive, CreatedByTask: b.TaskID,
	}
	id, err := s.sessStore.Create(r.Context(), rec)
	if err != nil {
		writeErr(w, 500, "落库失败："+err.Error())
		return
	}
	sh.SetID(id)
	s.sessReg.Add(sh)
	s.webshellAudit(r, "create id=%d kind=%s url=%s", id, info.Kind, b.URL)
	out := map[string]any{
		"id": id, "kind": info.Kind, "lang": info.Lang, "platform": info.Platform,
		"variant": info.Variant, "funcs": info.Funcs, "shell_type": shellTypeLabel(info),
	}
	if roeWarn != "" {
		out["roe_warning"] = roeWarn
	}
	writeJSON(w, 200, out)
}

// PATCH /api/webshell/{id} — 部分更新：只覆盖请求里出现的字段；连接模型或口令变了
// 就重新探测验证，探测失败不落库（避免"改了怎么连不上"）。
func (s *Server) webshellUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rec, err := s.sessStore.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rec == nil || !isWebShellKind(rec.Kind) {
		writeErr(w, 404, "WebShell 不存在")
		return
	}
	var p webshellPatch
	if err := decode(r, &p); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	var old session.Secret
	_ = json.Unmarshal(rec.Secret, &old)

	next := *rec // 先复制，再按请求里出现的字段覆盖（省略 = 保留）
	if p.Name != nil {
		next.Name = strings.TrimSpace(*p.Name)
	}
	if p.Remark != nil {
		next.Remark = strings.TrimSpace(*p.Remark)
	}
	if p.Method != nil {
		next.Method = *p.Method
	}
	if p.CmdParam != nil {
		next.CmdParam = *p.CmdParam
	}
	if p.Encoding != nil {
		next.Encoding = *p.Encoding
	}
	if p.TargetOS != nil {
		next.TargetOS = *p.TargetOS
	}
	if p.Lang != nil && strings.TrimSpace(*p.Lang) != "" {
		next.Lang = strings.TrimSpace(*p.Lang)
	}
	if p.TaskID != nil {
		if *p.TaskID > 0 {
			if _, ok := s.m.Task(strconv.FormatInt(*p.TaskID, 10)); !ok {
				writeErr(w, 400, fmt.Sprintf("关联任务 #%d 不存在", *p.TaskID))
				return
			}
		}
		next.CreatedByTask = *p.TaskID
	}
	if p.URL != nil {
		if u := strings.TrimSpace(*p.URL); u != "" {
			next.URL = u
		}
	}
	password, encKey := "", ""
	if p.Password != nil {
		password = *p.Password
	}
	if p.EncKey != nil {
		encKey = *p.EncKey
	}
	// 有口令/密钥、或连接模型变了 → 重新探测（避免"改了怎么还连不上"）。
	connChanged := next.URL != rec.URL || password != "" || encKey != "" ||
		next.Method != rec.Method || next.CmdParam != rec.CmdParam ||
		next.Encoding != rec.Encoding || next.TargetOS != rec.TargetOS ||
		next.Lang != rec.Lang
	if connChanged {
		ctx, cancel := context.WithTimeout(r.Context(), sessionProbeTimeout*6)
		defer cancel()
		pb := webshellBody{
			URL: next.URL, Lang: next.Lang, Password: password, EncKey: encKey,
			Method: next.Method, CmdParam: next.CmdParam, Encoding: next.Encoding, TargetOS: next.TargetOS,
		}
		if pb.Password == "" && encKey == "" {
			pb.Password = old.Password
		}
		sh, info, perr := probeShell(ctx, pb)
		if perr != nil {
			s.webshellAudit(r, "update id=%d url=%s FAILED: %v", id, next.URL, perr)
			writeErr(w, 502, "修改后探测失败（未保存）："+perr.Error())
			return
		}
		next.Kind, next.Lang = info.Kind, info.Lang
		next.Secret, _ = json.Marshal(sh.Secret())
		if err := s.sessStore.Update(ctx, &next); err != nil {
			writeErr(w, 500, "落库失败："+err.Error())
			return
		}
		s.sessReg.Remove(id)
		sh.SetID(id)
		s.sessReg.Add(sh)
		s.webshellAudit(r, "update id=%d kind=%s url=%s reprobed", id, info.Kind, next.URL)
		writeJSON(w, 200, map[string]any{"id": id, "kind": info.Kind, "lang": info.Lang, "platform": info.Platform, "reprobed": true})
		return
	}
	if err := s.sessStore.Update(r.Context(), &next); err != nil {
		writeErr(w, 500, "落库失败："+err.Error())
		return
	}
	s.webshellAudit(r, "update id=%d fields-only", id)
	writeJSON(w, 200, map[string]any{"id": id, "reprobed": false})
}

// DELETE /api/webshell/{id} — 删除（注册表 + 落库）。
func (s *Server) webshellDelete(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	inReg := s.sessReg.Remove(id) // Remove 内部关闭会话
	if err := s.sessStore.Delete(r.Context(), id); err != nil {
		writeErr(w, 500, "删除失败："+err.Error())
		return
	}
	s.webshellAudit(r, "delete id=%d was_live=%v", id, inReg)
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "was_live": inReg})
}

// POST /api/webshell/{id}/test — 测试连接（无害探针；失败诚实标 dead）。
func (s *Server) webshellTest(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sessionProbeTimeout)
	defer cancel()
	probeErr := sess.Test(ctx)
	if probeErr != nil {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.sessStore.UpdateStatus(dctx, id, db.SessionDead)
		dcancel()
		s.webshellAudit(r, "test id=%d dead: %v", id, probeErr)
		writeJSON(w, 200, map[string]any{"alive": false, "error": probeErr.Error()})
		return
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = s.sessStore.UpdateStatus(dctx, id, db.SessionAlive)
	dcancel()
	s.sessStore.Touch(r.Context(), id)
	s.webshellAudit(r, "test id=%d alive", id)
	writeJSON(w, 200, map[string]any{"alive": true})
}

// POST /api/webshell/{id}/chat — 开一个绑定该马的 AI 会话（返回会话 id，前端跳 /chat?c=）。
func (s *Server) webshellChat(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rec, err := s.sessStore.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rec == nil || !isWebShellKind(rec.Kind) {
		writeErr(w, 404, "WebShell 不存在")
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
	title := webShellConversationTitle(rec)
	conv, err := s.m.pg.CreateWebShellConversation(agentKey, title, id)
	if err != nil {
		writeErr(w, 500, "建会话失败："+err.Error())
		return
	}
	s.webshellAudit(r, "chat id=%d conv=%d agent=%s", id, conv.ID, agentKey)
	writeJSON(w, 200, map[string]any{"conversation_id": conv.ID, "agent_key": agentKey, "title": title})
}

// webShellConversationTitle 给绑定会话起个可读标题（不含口令）。
func webShellConversationTitle(rec *db.SessionRecord) string {
	name := strings.TrimSpace(rec.Name)
	if name == "" {
		name = hostOfURL(rec.URL)
	}
	return fmt.Sprintf("WebShell #%d · %s", rec.ID, name)
}

// hostOfURL 取 URL 的 host 部分（失败退回原串截断），标题用。
func hostOfURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if len(raw) > 40 {
			return raw[:40] + "…"
		}
		return raw
	}
	return u.Host
}

// ---------------- AI 会话绑定（工具门控 + 上下文） ----------------

// webShellBinding 是「本会话绑定了哪条马」的运行时信息，随 run ctx 传递。
type webShellBinding struct {
	SessionID int64
	Name      string
	Kind      string
	Lang      string
	Platform  string
	URL       string
}

type webShellBindKey struct{}

// withWebShellBinding 把绑定塞进 run ctx（conversations.go 里建 run 时调用）。
func withWebShellBinding(ctx context.Context, b webShellBinding) context.Context {
	return context.WithValue(ctx, webShellBindKey{}, b)
}

// webShellBindingFrom 取本 run 的绑定；未绑定返回 false。
func webShellBindingFrom(ctx context.Context) (webShellBinding, bool) {
	b, ok := ctx.Value(webShellBindKey{}).(webShellBinding)
	return b, ok
}

// webShellGuard 是 webshell 工具的会话级门控：**只在绑定会话里收窄**——
// 绑定了马的会话只能操作那条马（防止模型在"操作这台马"的会话里顺手打到别的会话，
// 也防止它把 session_id 记错）；未绑定的会话保持原行为（worker/主 Agent 的常规内网操作）。
func webShellGuard(ctx context.Context, sessionID int64) error {
	b, ok := webShellBindingFrom(ctx)
	if !ok {
		return nil
	}
	if sessionID != b.SessionID {
		return fmt.Errorf("本会话只绑定了 WebShell #%d（%s）；请对它操作，或到 WebShell 管理页处理别的会话", b.SessionID, b.URL)
	}
	return nil
}

// conversationWebShellBinding 解析会话绑定的马（conversations.webshell_session_id）。
// 会话/马不存在或已删除时返回 false（退回不绑定的常规会话，不阻断对话）。
func (s *Server) conversationWebShellBinding(c *db.Conversation) (webShellBinding, *db.SessionRecord, bool) {
	if c == nil || c.WebShellSessionID == nil || *c.WebShellSessionID <= 0 || s.sessStore == nil {
		return webShellBinding{}, nil, false
	}
	rec, err := s.sessStore.Get(context.Background(), *c.WebShellSessionID)
	if err != nil || rec == nil || !isWebShellKind(rec.Kind) {
		if err != nil {
			log.Printf("[webshell] 会话 %d 绑定解析失败（按不绑定继续）: %v", c.ID, err)
		}
		return webShellBinding{}, nil, false
	}
	var sec session.Secret
	_ = json.Unmarshal(rec.Secret, &sec)
	platform := firstNonEmpty(rec.TargetOS, sec.Platform)
	return webShellBinding{
		SessionID: rec.ID, Name: firstNonEmpty(rec.Name, rec.URL), Kind: rec.Kind,
		Lang: rec.Lang, Platform: platform, URL: rec.URL,
	}, rec, true
}

// webShellContextText 是给绑定会话的**用户消息前缀**：告诉模型它在操作哪条马、怎么操作。
// 刻意不含口令（模型不需要，工具自己会带）；每轮都拼一遍，长对话里也不会丢。
func webShellContextText(b webShellBinding) string {
	osName := b.Platform
	if osName == "" {
		osName = "未知（可用 session_exec 跑 `echo %OS%` 或 `uname -a` 判定）"
	}
	name := firstNonEmpty(b.Name, b.URL)
	return fmt.Sprintf("【本次对话绑定了一台 WebShell】\n"+
		"会话 ID: %d（%s）\n马型: %s · 目标系统: %s\n"+
		"你可以用 session_exec 执行命令、session_read/session_write 读写文件（会话 ID 传 %d，别用别的）；"+
		"命令按目标系统的语法写（Windows 用 cmd/PowerShell，Linux 用 POSIX shell）。"+
		"拿到结论后用 record_fact/insert_assets 等工具落库（若本会话有任务上下文）。\n\n用户请求：",
		b.SessionID, name, b.Kind, osName, b.SessionID)
}

// ---------------- 命令历史 / 资产登记 ----------------

// GET /api/webshell/{id}/history?limit=100 — 页面终端的执行历史（新→旧）。
func (s *Server) webshellHistory(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rec, err := s.sessStore.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 500, "会话读取失败: "+err.Error())
		return
	}
	if rec == nil || !isWebShellKind(rec.Kind) {
		writeErr(w, 404, "WebShell 不存在")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, e := strconv.Atoi(v); e == nil {
			limit = n
		}
	}
	items, err := s.m.PG().ListWebshellCommands(r.Context(), id, limit)
	if err != nil {
		writeErr(w, 500, "历史读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// DELETE /api/webshell/{id}/history — 清空该会话的人工执行历史。
func (s *Server) webshellClearHistory(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rec, err := s.sessStore.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 500, "会话读取失败: "+err.Error())
		return
	}
	if rec == nil || !isWebShellKind(rec.Kind) {
		writeErr(w, 404, "WebShell 不存在")
		return
	}
	if err := s.m.PG().ClearWebshellCommands(r.Context(), id); err != nil {
		writeErr(w, 500, "历史清理失败: "+err.Error())
		return
	}
	s.webshellAudit(r, "history-clear id=%d", id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/webshell/{id}/register-asset — 把这条马的 URL 登记为 endpoint 资产
// （幂等：已登记过直接返回原 asset_id）。人工登记的马没有任务归属，TaskID=0。
func (s *Server) webshellRegisterAsset(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rec, err := s.sessStore.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 500, "会话读取失败: "+err.Error())
		return
	}
	if rec == nil || !isWebShellKind(rec.Kind) {
		writeErr(w, 404, "WebShell 不存在")
		return
	}
	if rec.HostAssetID > 0 {
		writeJSON(w, 200, map[string]any{"asset_id": rec.HostAssetID, "existing": true})
		return
	}
	if s.m == nil || s.m.Assets() == nil {
		writeErr(w, 503, "资产子系统未就绪")
		return
	}
	aid, err := s.m.Assets().UpsertEndpoint(db.UpsertEndpointReq{
		URL: rec.URL, Method: "POST", TaskID: rec.CreatedByTask,
	})
	if err != nil {
		s.webshellAudit(r, "register-asset id=%d url=%s FAILED: %v", id, rec.URL, err)
		writeErr(w, 500, "登记资产失败: "+err.Error())
		return
	}
	s.sessStore.SetHostAsset(r.Context(), id, aid)
	s.webshellAudit(r, "register-asset id=%d url=%s asset=%d", id, rec.URL, aid)
	writeJSON(w, 200, map[string]any{"asset_id": aid, "existing": false})
}
