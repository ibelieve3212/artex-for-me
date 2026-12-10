package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/c2"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// c2TestServer 在 webshellTestServer 之上装 C2 子系统（真实 DB + 真实监听端口）。
func c2TestServer(t *testing.T) *Server {
	t.Helper()
	s := webshellTestServer(t)
	s.initC2()
	t.Cleanup(func() {
		s.c2mgr.StopAll()
	})
	return s
}

func c2FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// beaconClient 是测试用的最小 beacon：与 c2 协议完全独立地实现客户端侧。
type beaconClient struct {
	url    string
	token  string
	env    *c2.Envelope
	uuid   string
	client *http.Client
}

func newBeaconClient(t *testing.T, url, token, keyB64 string) *beaconClient {
	t.Helper()
	env, err := c2.ParseKey(keyB64)
	if err != nil {
		t.Fatal(err)
	}
	return &beaconClient{url: url, token: token, env: env, uuid: "uuid-" + token[:8], client: &http.Client{Timeout: 10 * time.Second}}
}

func (b *beaconClient) roundTrip(t *testing.T, m *c2.Message) *c2.Message {
	t.Helper()
	plain, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := b.env.SealGCM(plain)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"d": enc})
	req, _ := http.NewRequest(http.MethodPost, b.url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Implant-Token", b.token)
	resp, err := b.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("beacon status=%d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		D string `json:"d"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	raw, err := b.env.OpenGCM(out.D)
	if err != nil {
		t.Fatal(err)
	}
	return mustDecode(t, raw)
}

func mustDecode(t *testing.T, raw []byte) *c2.Message {
	t.Helper()
	m, err := c2.DecodeMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestC2HTTPBeaconEndToEnd：建监听器 → 启动 → beacon checkin → 下发 shell 任务 →
// 领取 → 结果回传 → 会话/任务/事件落库全部对上。
func TestC2HTTPBeaconEndToEnd(t *testing.T) {
	s := c2TestServer(t)
	port := c2FreePort(t)

	rec := &db.C2Listener{Name: "e2e-http", Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1",
		BindPort: port, Path: "/updates/check", Envelope: "auto"}
	id, err := s.c2Store.CreateListener(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), id) })
	if err := s.c2mgr.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}

	full, err := s.c2Store.GetListener(context.Background(), id)
	if err != nil || full == nil {
		t.Fatal(err)
	}
	if full.ImplantToken == "" || full.EncryptionKey == "" {
		t.Fatal("监听器密钥/token 未解密")
	}

	bc := newBeaconClient(t, fmt.Sprintf("http://127.0.0.1:%d/updates/check", port), full.ImplantToken, full.EncryptionKey)
	resp := bc.roundTrip(t, &c2.Message{Type: c2.TypeCheckin, Token: full.ImplantToken, Implant: &c2.ImplantInfo{
		UUID: bc.uuid, Hostname: "WIN-TEST", Username: "admin", OS: "windows", Arch: "amd64",
		PID: 4242, ProcessName: "powershell", IsAdmin: true, SleepSecs: 2,
	}})
	if resp.Type != c2.TypeBeacon || resp.SessionID <= 0 {
		t.Fatalf("checkin 回包不对: %+v", resp)
	}
	sid := resp.SessionID
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sid) })

	// 下一条 shell 任务
	taskID, err := s.c2Store.CreateC2Task(context.Background(), &db.C2Task{
		SessionID: sid, TaskType: "shell", Payload: json.RawMessage(`{"command":"whoami"}`),
		Status: db.C2TaskQueued, Source: "manual",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 心跳领取任务
	resp = bc.roundTrip(t, &c2.Message{Type: c2.TypeBeacon, SessionID: sid})
	if len(resp.Tasks) != 1 || resp.Tasks[0].ID != taskID || resp.Tasks[0].Command != "whoami" {
		t.Fatalf("任务未下发: %+v", resp.Tasks)
	}
	// 回传结果
	resp = bc.roundTrip(t, &c2.Message{Type: c2.TypeResult, SessionID: sid, Results: []c2.ResultMsg{
		{ID: taskID, Output: "win-test\\admin", Status: "success"},
	}})
	if resp.Type != c2.TypeBeacon {
		t.Fatalf("result 回包类型 %q", resp.Type)
	}

	// 验证落库
	task, err := s.c2Store.GetC2Task(context.Background(), taskID)
	if err != nil || task == nil {
		t.Fatal(err)
	}
	if task.Status != db.C2TaskSuccess || task.ResultText != "win-test\\admin" {
		t.Fatalf("任务结果未落库: %+v", task)
	}
	sess, err := s.c2Store.GetC2Session(context.Background(), sid)
	if err != nil || sess == nil {
		t.Fatal(err)
	}
	if sess.Hostname != "WIN-TEST" || !sess.IsAdmin || sess.ExternalIP != "127.0.0.1" {
		t.Fatalf("会话信息不对: %+v", sess)
	}
	events, _ := s.c2Store.ListC2Events(context.Background(), sid, 20)
	if len(events) == 0 {
		t.Fatal("上线事件未落库")
	}

	// 错误 token → 404；错误路径 → 404（伪装）
	bad := newBeaconClient(t, fmt.Sprintf("http://127.0.0.1:%d/updates/check", port), strings.Repeat("x", 32), full.EncryptionKey)
	body, _ := json.Marshal(map[string]string{"d": "AAAA"})
	req, _ := http.NewRequest(http.MethodPost, bad.url, bytes.NewReader(body))
	req.Header.Set("X-Implant-Token", bad.token)
	br, err := bad.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br.Body.Close()
	if br.StatusCode != http.StatusNotFound {
		t.Fatalf("错误 token 应伪装成 404，got %d", br.StatusCode)
	}
}

// TestC2HTTPBeaconCBCEnvelope：Windows 老 PS 只能做 AES-CBC+HMAC，服务端必须能收。
func TestC2HTTPBeaconCBCEnvelope(t *testing.T) {
	s := c2TestServer(t)
	port := c2FreePort(t)

	rec := &db.C2Listener{Name: "e2e-cbc", Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1",
		BindPort: port, Path: "/sync", Envelope: "cbc-hmac"}
	id, err := s.c2Store.CreateListener(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), id) })
	if err := s.c2mgr.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	full, _ := s.c2Store.GetListener(context.Background(), id)
	env, _ := c2.ParseKey(full.EncryptionKey)

	plain, _ := json.Marshal(&c2.Message{Type: c2.TypeCheckin, Token: full.ImplantToken, Implant: &c2.ImplantInfo{
		UUID: "cbc-uuid", Hostname: "LINUX-BOX", OS: "linux", Arch: "x86_64", SleepSecs: 1,
	}})
	enc, err := env.SealCBC(plain)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"d": enc})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/sync", port), bytes.NewReader(body))
	req.Header.Set("X-Implant-Token", full.ImplantToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cbc checkin status=%d", resp.StatusCode)
	}
	var out struct {
		D string `json:"d"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	raw, err := env.OpenCBC(out.D)
	if err != nil {
		t.Fatalf("server reply must also be CBC: %v", err)
	}
	msg := mustDecode(t, raw)
	if msg.SessionID <= 0 {
		t.Fatalf("cbc 会话未建立: %+v", msg)
	}
	_ = s.c2Store.DeleteC2Session(context.Background(), msg.SessionID)
}

// TestC2TCPReverseEndToEnd：TCP 长连接 checkin → 领任务 → 回结果。
func TestC2TCPReverseEndToEnd(t *testing.T) {
	s := c2TestServer(t)
	port := c2FreePort(t)
	rec := &db.C2Listener{Name: "e2e-tcp", Kind: db.C2KindTCPReverse, BindHost: "127.0.0.1",
		BindPort: port, Envelope: "auto"}
	id, err := s.c2Store.CreateListener(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), id) })
	if err := s.c2mgr.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	full, _ := s.c2Store.GetListener(context.Background(), id)
	env, _ := c2.ParseKey(full.EncryptionKey)

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	send := func(m *c2.Message) {
		plain, _ := json.Marshal(m)
		enc, err := env.SealGCM(plain)
		if err != nil {
			t.Fatal(err)
		}
		frame, _ := json.Marshal(map[string]string{"d": enc})
		if err := c2.WriteFrame(conn, frame); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() *c2.Message {
		raw, err := c2.ReadFrame(conn)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			D string `json:"d"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		plain, err := env.OpenGCM(out.D)
		if err != nil {
			t.Fatal(err)
		}
		return mustDecode(t, plain)
	}

	send(&c2.Message{Type: c2.TypeCheckin, Token: full.ImplantToken, Implant: &c2.ImplantInfo{
		UUID: "tcp-uuid", Hostname: "DMZ", OS: "linux", Arch: "amd64", SleepSecs: 2,
	}})
	resp := recv()
	if resp.SessionID <= 0 {
		t.Fatalf("tcp checkin 未建会话: %+v", resp)
	}
	sid := resp.SessionID
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sid) })

	taskID, _ := s.c2Store.CreateC2Task(context.Background(), &db.C2Task{
		SessionID: sid, TaskType: "shell", Payload: json.RawMessage(`{"command":"hostname"}`),
		Status: db.C2TaskQueued, Source: "manual",
	})
	// 客户端回一条"心跳/结果"组合：先发 beacon 领任务
	send(&c2.Message{Type: c2.TypeBeacon, SessionID: sid})
	resp = recv()
	if len(resp.Tasks) != 1 || resp.Tasks[0].ID != taskID {
		t.Fatalf("tcp 任务未下发: %+v", resp)
	}
	send(&c2.Message{Type: c2.TypeResult, SessionID: sid, Results: []c2.ResultMsg{
		{ID: taskID, Output: "DMZ", Status: "success"},
	}})
	_ = recv()
	task, _ := s.c2Store.GetC2Task(context.Background(), taskID)
	if task == nil || task.Status != db.C2TaskSuccess || task.ResultText != "DMZ" {
		t.Fatalf("tcp 任务结果未落库: %+v", task)
	}
}

// TestC2CrossListenerSessionRejected：监听器 A 的 beacon 不能领取监听器 B 会话的任务。
func TestC2CrossListenerSessionRejected(t *testing.T) {
	s := c2TestServer(t)
	portA, portB := c2FreePort(t), c2FreePort(t)
	mk := func(name string, port int) int64 {
		id, err := s.c2Store.CreateListener(context.Background(), &db.C2Listener{
			Name: name, Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1", BindPort: port,
			Path: "/x", Envelope: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), id) })
		if err := s.c2mgr.Start(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	idA, idB := mk("A", portA), mk("B", portB)
	fullA, _ := s.c2Store.GetListener(context.Background(), idA)
	fullB, _ := s.c2Store.GetListener(context.Background(), idB)
	bcB := newBeaconClient(t, fmt.Sprintf("http://127.0.0.1:%d/x", portB), fullB.ImplantToken, fullB.EncryptionKey)
	resp := bcB.roundTrip(t, &c2.Message{Type: c2.TypeCheckin, Token: fullB.ImplantToken,
		Implant: &c2.ImplantInfo{UUID: "b-1", Hostname: "B", OS: "linux", SleepSecs: 5}})
	sidB := resp.SessionID
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sidB) })

	// A 的 beacon 拿 B 的 session_id 领任务 → 必须 404（未知会话）
	bcA := newBeaconClient(t, fmt.Sprintf("http://127.0.0.1:%d/x", portA), fullA.ImplantToken, fullA.EncryptionKey)
	plain, _ := json.Marshal(&c2.Message{Type: c2.TypeBeacon, SessionID: sidB})
	enc, _ := bcA.env.SealGCM(plain)
	body, _ := json.Marshal(map[string]string{"d": enc})
	req, _ := http.NewRequest(http.MethodPost, bcA.url, bytes.NewReader(body))
	req.Header.Set("X-Implant-Token", fullA.ImplantToken)
	r, err := bcA.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("跨监听器会话必须伪装 404，got %d", r.StatusCode)
	}
}

// TestC2SessionChatCreatesBinding：C2 页「用 AI 对话操作」把 conversation 绑到会话。
func TestC2SessionChatCreatesBinding(t *testing.T) {
	s := c2TestServer(t)
	lid, err := s.c2Store.CreateListener(context.Background(), &db.C2Listener{
		Name: "chat-fixture", Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1",
		BindPort: 1, Path: "/x", Envelope: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), lid) })
	sess, _, err := s.c2Store.UpsertC2Session(context.Background(), &db.C2Session{
		ListenerID: lid, ImplantUUID: "chat-uuid", Hostname: "chat-host", OS: "linux", SleepSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.ID
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sid) })

	w := retestRequest(s.c2Chat, http.MethodPost, sid, `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", w.Code, w.Body)
	}
	var out struct {
		ConversationID int64 `json:"conversation_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(out.ConversationID) })
	conv, err := s.m.pg.GetConversation(out.ConversationID)
	if err != nil || conv == nil || conv.C2SessionID == nil || *conv.C2SessionID != sid {
		t.Fatalf("会话未绑定 C2: %+v err=%v", conv, err)
	}
	b, ok := s.conversationC2Binding(conv)
	if !ok || b.SessionID != sid {
		t.Fatalf("绑定解析失败: %+v ok=%v", b, ok)
	}
}

// TestC2DangerousTaskGoesThroughApproval：危险任务必须进 intercept 审批队列；
// 无人审批时按超时拒绝，任务标 blocked 且不会下发给 beacon。
func TestC2DangerousTaskGoesThroughApproval(t *testing.T) {
	s := c2TestServer(t)
	port := c2FreePort(t)
	lid, err := s.c2Store.CreateListener(context.Background(), &db.C2Listener{
		Name: "approval", Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1", BindPort: port,
		Path: "/a", Envelope: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), lid) })
	sess, _, err := s.c2Store.UpsertC2Session(context.Background(), &db.C2Session{
		ListenerID: lid, ImplantUUID: "appr-uuid", Hostname: "h", OS: "linux", SleepSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sess.ID) })

	// 直接调审批钩子：把超时压到 1 秒（模拟无人值守），确认它走的是 intercept 队列
	// 且超时拒绝。
	if s.m.interceptor == nil {
		s.m.interceptor = intercept.New(s.m.pg)
	}
	s.c2ApprovalTimeout = 2 * time.Second
	done := make(chan error, 1)
	go func() {
		payload, _ := json.Marshal(map[string]any{"path": "/tmp/x", "data": "AAAA"})
		done <- s.c2mgr.ApproveTask(context.Background(), sess, "upload", payload)
	}()
	start := time.Now()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("upload 任务未审批时不应放行")
		}
		if !strings.Contains(err.Error(), "审批") {
			t.Fatalf("拒绝原因应说明审批: %v", err)
		}
		// 必须真的进队列等待超时，而不是因建 pending 失败被秒拒。
		if elapsed := time.Since(start); elapsed < 1500*time.Millisecond {
			t.Fatalf("审批在 %v 就返回，疑似没进 pending 队列: %v", elapsed, err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("审批钩子没有返回（可能没走 intercept 超时）")
	}
	// pending 行必须落库（conversation_id 为 NULL，审批页可见）。
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM intercept_pending WHERE tool_name LIKE 'c2_task:%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("审批记录未落库")
	}

	// 非危险任务不审批、直接放行。
	if err := s.c2mgr.ApproveTask(context.Background(), sess, "shell", json.RawMessage(`{"command":"id"}`)); err != nil {
		t.Fatalf("shell 任务不应被审批拦截: %v", err)
	}
}

// upload/download 任务完成后必须登记 c2_files（审计链路不能断）。
func TestC2FileRecordsOnFileTasks(t *testing.T) {
	s := c2TestServer(t)
	lid, err := s.c2Store.CreateListener(context.Background(), &db.C2Listener{
		Name: "files", Kind: db.C2KindHTTPBeacon, BindHost: "127.0.0.1", BindPort: 1,
		Path: "/f", Envelope: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteListener(context.Background(), lid) })
	sess, _, err := s.c2Store.UpsertC2Session(context.Background(), &db.C2Session{
		ListenerID: lid, ImplantUUID: "files-uuid", Hostname: "fh", OS: "linux", SleepSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.c2Store.DeleteC2Session(context.Background(), sess.ID) })

	// upload：payload 里的 data 就是写入内容
	up, _ := json.Marshal(map[string]any{"path": "/tmp/up.txt", "data": base64.StdEncoding.EncodeToString([]byte("hello"))})
	upID, err := s.c2Store.CreateC2Task(context.Background(), &db.C2Task{
		SessionID: sess.ID, TaskType: "upload", Payload: up, Status: db.C2TaskQueued, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	// 走 Manager 的结果处理路径
	s.c2mgr.ApplyResults(context.Background(), sess, []c2.ResultMsg{{ID: upID, Output: "uploaded", Status: "success"}})

	// download：回包是 base64 内容，平台落盘
	down, _ := json.Marshal(map[string]any{"path": "/tmp/down.bin"})
	downID, err := s.c2Store.CreateC2Task(context.Background(), &db.C2Task{
		SessionID: sess.ID, TaskType: "download", Payload: down, Status: db.C2TaskQueued, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	s.c2mgr.ApplyResults(context.Background(), sess, []c2.ResultMsg{
		{ID: downID, Output: base64.StdEncoding.EncodeToString([]byte("downloaded-bytes")), Status: "success"}})

	files, err := s.c2Store.ListC2Files(context.Background(), sess.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	var upRec, downRec *db.C2File
	for _, f := range files {
		switch f.Direction {
		case "upload":
			upRec = f
		case "download":
			downRec = f
		}
	}
	if upRec == nil || upRec.SizeBytes != 5 || upRec.SHA256 == "" {
		t.Fatalf("upload 记录不对: %+v", upRec)
	}
	if downRec == nil || downRec.SizeBytes != int64(len("downloaded-bytes")) || downRec.LocalPath == "" {
		t.Fatalf("download 记录不对: %+v", downRec)
	}
	if b, err := os.ReadFile(downRec.LocalPath); err != nil || string(b) != "downloaded-bytes" {
		t.Fatalf("download 落盘内容不对: %q %v", b, err)
	}
	t.Cleanup(func() { _ = os.Remove(downRec.LocalPath) })
}
