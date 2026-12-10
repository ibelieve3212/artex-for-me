// intranet_api.go 是「会话（立足点）管理」的 HTTP 面：面向前端页面的执行/文件操作
// 接口。原仓库此前只有 agent 工具（session_exec / session_read ...），没有给人用的
// HTTP 管理端点，而移植过来的 WebShell 管理页直接调 /api/sessions/{id}/exec|list|read|
// write|probe|download，所以这一层必须一起带过来。
//
// 与改版 intranet.go 的差别：只取会话管理这一段，隧道/凭据/topology 的路由没搬
// （原仓库那两块只有 agent 工具，搬了会与既有实现重复定义）。
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/session"
)

func (s *Server) auditIntranet(r *http.Request, format string, args ...any) {
	op := "unknown"
	if tok := extractToken(r); tok != "" {
		if claims, err := parseAccessToken(tok, s.jwtKey); err == nil && claims.Subject != "" {
			op = claims.Subject
		}
	}
	log.Printf("[intranet] op=%s remote=%s %s", op, r.RemoteAddr, fmt.Sprintf(format, args...))
}

// intranetSessionsReady 是路由级前置:会话子系统(DB/注册表)未就绪时写 503。

func parseTaskIDQuery(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := strings.TrimSpace(r.URL.Query().Get("task_id"))
	if v == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "非法 task_id: "+v)
		return 0, false
	}
	return id, true
}

// GET /api/intranet/topology?task_id= — 纯组装,只读。

func (s *Server) intranetListSessions(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	taskID, ok := parseTaskIDQuery(w, r)
	if !ok {
		return
	}
	recs, err := s.sessStore.List(r.Context(), "")
	if err != nil {
		writeErr(w, 500, "会话台账读取失败: "+err.Error())
		return
	}
	if taskID > 0 {
		filtered := recs[:0]
		for _, rec := range recs {
			if rec.CreatedByTask == taskID {
				filtered = append(filtered, rec)
			}
		}
		recs = filtered
	}
	items := []map[string]any{}
	for _, rec := range recs {
		items = append(items, sessionItem(rec))
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// GET /api/sessions/{id} — 单条详情。

func (s *Server) intranetGetSession(w http.ResponseWriter, r *http.Request) {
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
	if rec == nil {
		writeErr(w, 404, fmt.Sprintf("会话 %d 不存在", id))
		return
	}
	writeJSON(w, 200, sessionItem(rec))
}

// lookupLiveSession 取注册表活会话;查无/已死返回带语义错误(人工通道文案)。

func (s *Server) intranetExec(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Command = strings.TrimSpace(a.Command)
	if a.Command == "" {
		writeErr(w, 400, "command 必填")
		return
	}
	if a.Timeout <= 0 {
		a.Timeout = 15
	}
	if a.Timeout > 300 {
		a.Timeout = 300 // 人工通道上限,防页面挂死长命令
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	start := time.Now()
	stdout, stderr, execErr := sess.Exec(r.Context(), a.Command, time.Duration(a.Timeout)*time.Second)
	ms := time.Since(start).Milliseconds()
	s.sessStore.Touch(r.Context(), id)
	// 驱动内部用 context.WithTimeout 实现超时,错误文本含 "deadline exceeded"。
	timedOut := execErr != nil && (errors.Is(r.Context().Err(), context.DeadlineExceeded) ||
		strings.Contains(execErr.Error(), "deadline exceeded"))
	if execErr != nil && !timedOut {
		s.recordWebshellCommand(r.Context(), id, sess.Kind(), a.Command, stdout, execErr.Error(), ms, false)
		s.auditIntranet(r, "exec session=%d cmd=%q ms=%d 失败: %v", id, a.Command, ms, execErr)
		writeErr(w, 502, "执行失败: "+execErr.Error())
		return
	}
	s.recordWebshellCommand(r.Context(), id, sess.Kind(), a.Command, stdout, stderr, ms, !timedOut)
	s.auditIntranet(r, "exec session=%d cmd=%q ms=%d timed_out=%v stdout=%dB",
		id, a.Command, ms, timedOut, len(stdout))
	out := map[string]any{
		"stdout": truncateOutput(stdout), "stderr": truncateOutput(stderr),
		"ms": ms, "timed_out": timedOut,
	}
	if timedOut {
		out["error"] = "执行超时: " + execErr.Error()
	}
	if len(stdout) > maxSessionToolOutput || len(stderr) > maxSessionToolOutput {
		out["truncated"] = true
	}
	writeJSON(w, 200, out)
}

// recordWebshellCommand 把人工 exec 落进 WebShell 页面历史；只记 HTTP 马。
// 历史写入失败只打日志，绝不影响命令结果（命令已经执行完了）。

func (s *Server) intranetDownloadFile(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		writeErr(w, 400, "path 必填")
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	data, err := sess.ReadFile(r.Context(), p)
	s.sessStore.Touch(r.Context(), id)
	if err != nil {
		s.auditIntranet(r, "download session=%d path=%q 失败: %v", id, p, err)
		writeErr(w, 502, "下载失败: "+err.Error())
		return
	}
	if len(data) > maxSessionDownload {
		writeErr(w, 413, fmt.Sprintf("文件 %d 字节，超过下载上限 %d 字节", len(data), maxSessionDownload))
		return
	}
	name := p
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		name = "download.bin"
	}
	ascii := strings.Map(func(c rune) rune {
		if c < 128 && c != '"' && c != '\\' {
			return c
		}
		return '_'
	}, name)
	if ascii == "" {
		ascii = "download.bin"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii, url.PathEscape(name)))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	s.auditIntranet(r, "download session=%d path=%q size=%dB", id, p, len(data))
	_, _ = w.Write(data)
}

// POST /api/sessions/{id}/probe — 人工触发探活:对会话执行无害 Test() 探针
// (10s 超时)。成功 → status=alive + 刷新 last_beat;失败 → 诚实标 dead
// (治理「靶场已停、台账仍显示存活」的假存活)。返回 {alive, ms, error?}。

func (s *Server) intranetProbeSession(w http.ResponseWriter, r *http.Request) {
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
	start := time.Now()
	probeErr := sess.Test(ctx)
	ms := time.Since(start).Milliseconds()
	if probeErr != nil {
		// 标 dead 用独立短 ctx:探活 ctx 可能已随超时取消,标死必须落库。
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		uerr := s.sessStore.UpdateStatus(dctx, id, db.SessionDead)
		dcancel()
		if uerr != nil {
			writeErr(w, 500, "探活失败且状态落库失败: "+uerr.Error())
			return
		}
		s.auditIntranet(r, "probe session=%d ms=%d dead: %v", id, ms, probeErr)
		writeJSON(w, 200, map[string]any{"alive": false, "ms": ms, "error": probeErr.Error()})
		return
	}
	// 探活成功:状态归 alive(可从 dead 复活)并刷新心跳。
	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	uerr := s.sessStore.UpdateStatus(dctx, id, db.SessionAlive)
	dcancel()
	if uerr != nil {
		writeErr(w, 500, "状态落库失败: "+uerr.Error())
		return
	}
	s.sessStore.Touch(r.Context(), id)
	s.auditIntranet(r, "probe session=%d ms=%d alive", id, ms)
	writeJSON(w, 200, map[string]any{"alive": true, "ms": ms})
}

// shellQuote 复用 customtool.go 的同款实现(单引号包裹,' → '\'')。

type dirEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// parseLsLa 把 `ls -la` 输出解析为条目列表(纯函数,可测)。
// 跳过 total 行、. / ..、无法识别的行;symlink 的 "name -> target" 只留 name。

func (s *Server) intranetListDir(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Path = strings.TrimSpace(a.Path)
	if a.Path == "" {
		writeErr(w, 400, "path 必填")
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	// PHP 马：用 PHP scandir/stat 列目录，不经过 shell（safe_mode 目标唯一可行路径）。
	if pl, ok := sess.(interface {
		PHPNative() bool
		ListDir(context.Context, string) ([]session.FsEntry, error)
	}); ok && pl.PHPNative() {
		entries, lerr := pl.ListDir(r.Context(), a.Path)
		s.sessStore.Touch(r.Context(), id)
		if lerr != nil {
			writeErr(w, 502, "列目录失败: "+lerr.Error())
			return
		}
		items := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			items = append(items, map[string]any{"name": e.Name, "is_dir": e.IsDir, "size": e.Size})
		}
		writeJSON(w, 200, map[string]any{"entries": items})
		return
	}
	// Windows 马不能发 `ls -la`（cmd.exe 直接报「不是内部或外部命令」→ 前端整页 502）。
	// 用 forfiles 输出「是否目录 大小 相对路径」的稳定格式，不依赖 dir 的本地化表头。
	if pl, ok := sess.(interface{ Platform() string }); ok && pl.Platform() == "windows" {
		p := strings.TrimRight(a.Path, `\/`)
		if p == "" {
			p = a.Path // 根目录 "C:\" 去掉尾部反斜杠会变成 "C:"，语义会跑偏
		}
		stdout, _, err := sess.Exec(r.Context(),
			`forfiles /p "`+p+`" /c "cmd /c echo @isdir @fsize @relpath"`, 20*time.Second)
		s.sessStore.Touch(r.Context(), id)
		if err != nil {
			writeErr(w, 502, "列目录失败: "+err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"entries": parseForfiles(stdout)})
		return
	}
	stdout, _, err := sess.Exec(r.Context(), "ls -la "+shellQuote(a.Path), 15*time.Second)
	s.sessStore.Touch(r.Context(), id)
	if err != nil {
		writeErr(w, 502, "列目录失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"entries": parseLsLa(stdout)})
}

// POST /api/sessions/{id}/read {path} → {content?|content_base64?, truncated}。

func (s *Server) intranetReadFile(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Path = strings.TrimSpace(a.Path)
	if a.Path == "" {
		writeErr(w, 400, "path 必填")
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	data, err := sess.ReadFile(r.Context(), a.Path)
	s.sessStore.Touch(r.Context(), id)
	if err != nil {
		writeErr(w, 502, "读取失败: "+err.Error())
		return
	}
	s.auditIntranet(r, "read session=%d path=%q size=%dB", id, a.Path, len(data))
	out := map[string]any{"size": len(data)}
	truncated := false
	if len(data) > maxSessionToolOutput {
		data = data[:maxSessionToolOutput]
		truncated = true
	}
	if utf8.Valid(data) {
		out["content"] = string(data)
	} else {
		out["content_base64"] = base64.StdEncoding.EncodeToString(data)
	}
	if truncated {
		out["truncated"] = true
	}
	writeJSON(w, 200, out)
}

// POST /api/sessions/{id}/write {path, content_base64} → {ok, bytes}。
// 高危写操作:无论成败都记审计日志。

func (s *Server) intranetWriteFile(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	// 上传是 base64 JSON body：32MB 原文约 43MB，留余量封顶 64MB，避免无界读内存。
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Path          string `json:"path"`
		ContentBase64 string `json:"content_base64"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Path = strings.TrimSpace(a.Path)
	if a.Path == "" {
		writeErr(w, 400, "path 必填")
		return
	}
	data, err := base64.StdEncoding.DecodeString(a.ContentBase64)
	if err != nil {
		writeErr(w, 400, "content_base64 解码失败: "+err.Error())
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	if err := sess.WriteFile(r.Context(), a.Path, data); err != nil {
		s.auditIntranet(r, "write session=%d path=%q bytes=%d 失败: %v", id, a.Path, len(data), err)
		writeErr(w, 502, "写入失败: "+err.Error())
		return
	}
	s.sessStore.Touch(r.Context(), id)
	s.auditIntranet(r, "write session=%d path=%q bytes=%d 成功", id, a.Path, len(data))
	writeJSON(w, 200, map[string]any{"ok": true, "bytes": len(data)})
}

// POST /api/sessions/{id}/eval {code, timeout?} — 人工在 PHP 马上执行 PHP 代码。
// 与 session_eval 工具同一驱动路径；safe_mode 目标上替代 shell 执行。

func (s *Server) intranetEval(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Code    string `json:"code"`
		Timeout int    `json:"timeout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Code = strings.TrimSpace(a.Code)
	if a.Code == "" {
		writeErr(w, 400, "code 必填")
		return
	}
	if a.Timeout <= 0 {
		a.Timeout = 30
	}
	if a.Timeout > 120 {
		a.Timeout = 120
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	ev, ok := sess.(interface {
		EvalPHP(context.Context, string, time.Duration) (string, error)
	})
	if !ok {
		writeErr(w, 501, "该会话不支持 PHP eval（不是 php/phpxor 马）")
		return
	}
	start := time.Now()
	out, execErr := ev.EvalPHP(r.Context(), a.Code, time.Duration(a.Timeout)*time.Second)
	ms := time.Since(start).Milliseconds()
	s.sessStore.Touch(r.Context(), id)
	errText := ""
	if execErr != nil {
		errText = execErr.Error()
	}
	s.recordWebshellCommand(r.Context(), id, sess.Kind(), a.Code, out, errText, ms, execErr == nil)
	if execErr != nil {
		s.auditIntranet(r, "eval session=%d ms=%d 失败: %v", id, ms, execErr)
		writeErr(w, 502, "PHP 执行失败: "+execErr.Error())
		return
	}
	s.auditIntranet(r, "eval session=%d ms=%d stdout=%dB", id, ms, len(out))
	writeJSON(w, 200, map[string]any{"stdout": truncateOutput(out), "ms": ms})
}

// POST /api/sessions/{id}/fileop {op, path, to?} — 删除/重命名/新建目录。
// PHP 马走 PHP 文件函数；其它马走 shell。

func (s *Server) intranetFileOp(w http.ResponseWriter, r *http.Request) {
	if !s.intranetSessionsReady(w) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var a struct {
		Op   string `json:"op"`
		Path string `json:"path"`
		To   string `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, 400, "请求体 JSON 解析失败: "+err.Error())
		return
	}
	a.Op = strings.ToLower(strings.TrimSpace(a.Op))
	a.Path = strings.TrimSpace(a.Path)
	a.To = strings.TrimSpace(a.To)
	if a.Path == "" {
		writeErr(w, 400, "path 必填")
		return
	}
	sess, err := s.lookupLiveSession(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	type fileOp interface {
		DeleteFile(context.Context, string) error
		RenameFile(context.Context, string, string) error
		Mkdir(context.Context, string) error
	}
	fo, ok := sess.(fileOp)
	if !ok {
		writeErr(w, 501, "该会话不支持文件操作")
		return
	}
	switch a.Op {
	case "delete":
		err = fo.DeleteFile(r.Context(), a.Path)
	case "rename":
		if a.To == "" {
			writeErr(w, 400, "rename 需要 to")
			return
		}
		err = fo.RenameFile(r.Context(), a.Path, a.To)
	case "mkdir":
		err = fo.Mkdir(r.Context(), a.Path)
	default:
		writeErr(w, 400, "op 只支持 delete / rename / mkdir")
		return
	}
	if err != nil {
		s.auditIntranet(r, "fileop session=%d op=%s path=%q 失败: %v", id, a.Op, a.Path, err)
		writeErr(w, 502, "文件操作失败: "+err.Error())
		return
	}
	s.sessStore.Touch(r.Context(), id)
	s.auditIntranet(r, "fileop session=%d op=%s path=%q ok", id, a.Op, a.Path)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// DELETE /api/sessions/{id} — 关闭并从注册表/DB 移除(幂等:已不存在也 ok)。

func (s *Server) intranetDeleteSession(w http.ResponseWriter, r *http.Request) {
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
		writeErr(w, 500, "会话删除失败: "+err.Error())
		return
	}
	s.auditIntranet(r, "delete session=%d in_registry=%v", id, inReg)
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "was_live": inReg})
}

// GET /api/tunnels?task_id= — 台账全量(含 stopped,全字段);
// 传 task_id 时只留本任务的隧道,不传保持全局视图(兼容旧前端)。
// 注意:deploy_params 含隧道 auth token(平台自造一次性令牌),仅 JWT 后可见。

// maxSessionDownload 是下载接口的单文件上限（驱动会把整个文件读进内存）。
const maxSessionDownload = 32 << 20

func (s *Server) recordWebshellCommand(ctx context.Context, sessionID int64, kind, cmd, stdout, stderr string, ms int64, ok bool) {
	if !isWebShellKind(kind) || s.m == nil || s.m.PG() == nil {
		return
	}
	dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rec := &db.WebshellCommand{
		SessionID: sessionID,
		Command:   clipUTF8(cmd, 2048),
		Stdout:    clipUTF8(stdout, 16<<10),
		Stderr:    clipUTF8(stderr, 4<<10),
		Ms:        int(ms),
		OK:        ok,
	}
	if err := s.m.PG().AddWebshellCommand(dctx, rec); err != nil {
		log.Printf("[webshell] 历史写入失败 session=%d: %v", sessionID, err)
	}
}

// clipUTF8 按字节上限截断，并退到合法的多字节边界（避免把 UTF-8 字符切一半）。

// parseForfiles 解析 `forfiles /c "cmd /c echo @isdir @fsize @relpath"` 的输出：
// 每行形如 `FALSE 1234 ".\a.txt"` / `TRUE <DIR> ".\sub"`。名字可能含空格，所以
// 取整行第一个与最后一个双引号之间的内容，而不是按空白切分。目录为空时 forfiles
// 以非零退出且无输出 —— 这里自然得到空列表。
func parseForfiles(out string) []dirEntry {
	entries := []dirEntry{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		isDir := strings.EqualFold(f[0], "TRUE")
		var size int64
		if !isDir {
			size, _ = strconv.ParseInt(f[1], 10, 64)
		}
		i, j := strings.Index(line, `"`), strings.LastIndex(line, `"`)
		if i < 0 || j <= i {
			continue
		}
		name := line[i+1 : j]
		if k := strings.LastIndexAny(name, `\/`); k >= 0 {
			name = name[k+1:]
		}
		name = strings.TrimSpace(name)
		if name == "" || name == "." || name == ".." {
			continue
		}
		entries = append(entries, dirEntry{Name: name, IsDir: isDir, Size: size})
	}
	return entries
}

func parseLsLa(out string) []dirEntry {
	entries := []dirEntry{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		fields := strings.Fields(line)
		// perms links owner group size mon day time/year name...
		if len(fields) < 9 {
			continue
		}
		perms := fields[0]
		if len(perms) != 10 || !strings.ContainsRune("-dlbcps", rune(perms[0])) {
			continue
		}
		size, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil {
			continue
		}
		name := strings.Join(fields[8:], " ")
		if i := strings.Index(name, " -> "); perms[0] == 'l' && i >= 0 {
			name = name[:i]
		}
		if name == "." || name == ".." || name == "" {
			continue
		}
		entries = append(entries, dirEntry{Name: name, IsDir: perms[0] == 'd', Size: size})
	}
	return entries
}

// POST /api/sessions/{id}/list {path} → {entries:[{name,is_dir,size}]}。
// 驱动无 ListDir 抽象,统一走 `ls -la` 经 Exec 解析(Windows 马会报驱动错误)。

// parseLsLa 把 `ls -la` 输出解析为条目列表(纯函数,可测)。
// 跳过 total 行、. / ..、无法识别的行;symlink 的 "name -> target" 只留 name。

func clipUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	b := []byte(s)[:max]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b) + "…"
}

// GET /api/sessions/{id}/download?path= — 原样下载目标侧文件。
