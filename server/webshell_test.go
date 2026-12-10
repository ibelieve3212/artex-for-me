package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/session"
)

// fakeCmdShell 是一台「命令马」的最小仿真，够跑通探针（echo 哨兵）与 echo 回显：
// 探针会问 `echo <start>$((40+2))<end> 2>&1`，把算术求值成 42 再回显即可判成 phpcmd。
type fakeCmdShell struct {
	mu     sync.Mutex
	last   map[string][]string
	method string
}

func (f *fakeCmdShell) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	// 菜刀式（单字段）与双字段马（pass + cmd）都要取到**载荷**：口令一般很短，
	// 命令总是更长，所以取最长值最稳（也避开 map 迭代顺序的随机性）。
	payload := ""
	for _, v := range r.Form {
		if len(v) > 0 && len(v[0]) > len(payload) {
			payload = v[0]
		}
	}
	f.mu.Lock()
	f.last, f.method = r.Form, r.Method
	f.mu.Unlock()
	out := strings.TrimPrefix(strings.TrimSpace(payload), "echo ")
	out = strings.TrimSuffix(out, " 2>&1")
	out = strings.ReplaceAll(out, "$((40+2))", "42")
	_, _ = io.WriteString(w, strings.Trim(out, `"`))
}

func newFakeShell(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(&fakeCmdShell{})
	t.Cleanup(srv.Close)
	return srv
}

// webshellTestServer 在既有测试夹具之上把会话子系统装起来（jwtKey + store + registry）。
func webshellTestServer(t *testing.T) *Server {
	t.Helper()
	s, _ := newRetestServer(t)
	key := []byte("0123456789abcdef0123456789abcdef")
	s.jwtKey = key
	s.sessStore = db.NewSessionStore(s.m.pg, key)
	s.sessReg = session.NewRegistry()
	return s
}

// WebShell 管理面端到端：建（探针→落库→注册表）→ 列表（含连接模型、无 secret）→
// 测试连接 → 开绑定会话 → 删除。
func TestWebShellManageEndToEnd(t *testing.T) {
	s := webshellTestServer(t)
	fake := newFakeShell(t)

	body := `{"name":"测试马","url":"` + fake.URL + `","password":"cmd","lang":"phpcmd",` +
		`"method":"GET","cmd_param":"cmd","encoding":"auto","target_os":"linux","remark":"e2e"}`
	w := retestRequest(s.webshellCreate, http.MethodPost, 0, body)
	if w.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body)
	}
	var created struct {
		ID   int64  `json:"id"`
		Kind string `json:"kind"`
		Lang string `json:"lang"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID <= 0 || created.Kind != "http_phpcmd" {
		t.Fatalf("create 结果不对: %+v body=%s", created, w.Body)
	}
	id := created.ID
	t.Cleanup(func() { _ = s.sessStore.Delete(context.Background(), id) })

	// 列表：带连接模型展示列，且绝不回传 secret
	w = retestRequest(s.webshellList, http.MethodGet, 0, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d", w.Code)
	}
	var listed struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	for _, it := range listed.Items {
		if int64(it["id"].(float64)) == id {
			row = it
		}
	}
	if row == nil {
		t.Fatalf("列表里没有新建的马: %s", w.Body)
	}
	if row["name"] != "测试马" || row["method"] != "GET" || row["target_os"] != "linux" {
		t.Fatalf("连接模型列缺失: %v", row)
	}
	if _, hasSecret := row["secret"]; hasSecret {
		t.Fatal("列表投影绝不能包含 secret")
	}

	// 测试连接：探针回显命中 → alive
	w = retestRequest(s.webshellTest, http.MethodPost, id, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"alive":true`) {
		t.Fatalf("test status=%d body=%s", w.Code, w.Body)
	}

	// 开绑定会话：conversations.webshell_session_id 落库 + 绑定可解析
	w = retestRequest(s.webshellChat, http.MethodPost, id, `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", w.Code, w.Body)
	}
	var chatted struct {
		ConversationID int64 `json:"conversation_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &chatted); err != nil {
		t.Fatal(err)
	}
	if chatted.ConversationID <= 0 {
		t.Fatalf("chat 未返回会话 id: %s", w.Body)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(chatted.ConversationID) })
	conv, err := s.m.pg.GetConversation(chatted.ConversationID)
	if err != nil || conv == nil || conv.WebShellSessionID == nil || *conv.WebShellSessionID != id {
		t.Fatalf("会话未绑定到该马: %+v err=%v", conv, err)
	}
	b, rec, ok := s.conversationWebShellBinding(conv)
	if !ok || b.SessionID != id || rec == nil {
		t.Fatalf("绑定解析失败: %+v ok=%v", b, ok)
	}
	if txt := webShellContextText(b); !strings.Contains(txt, "会话 ID: ") || !strings.Contains(txt, "session_exec") {
		t.Fatalf("绑定上下文文本不完整: %q", txt)
	}

	// 删除
	w = retestRequest(s.webshellDelete, http.MethodDelete, id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body)
	}
	if rec, err := s.sessStore.Get(context.Background(), id); err != nil || rec != nil {
		t.Fatalf("删除后仍能查到: rec=%v err=%v", rec, err)
	}
}

// 会话级门控：绑定了某条马的会话只能操作那条马；未绑定的会话保持原行为。
func TestWebShellGuardScopedToBinding(t *testing.T) {
	plain := context.Background()
	if err := webShellGuard(plain, 9); err != nil {
		t.Fatalf("未绑定时不该拦截: %v", err)
	}
	bound := withWebShellBinding(plain, webShellBinding{SessionID: 7, URL: "http://t/x.php"})
	if err := webShellGuard(bound, 7); err != nil {
		t.Fatalf("绑定会话操作本马应放行: %v", err)
	}
	err := webShellGuard(bound, 8)
	if err == nil || !strings.Contains(err.Error(), "#7") {
		t.Fatalf("绑定会话操作别的马必须被拒并点明绑定的 id，实际: %v", err)
	}
}

// WebShell 页的「用 AI 对话操作」默认开 mainagent 会话：seed 必须（幂等地）把会话工具
// 绑到 mainagent，否则那种会话建出来却没有工具可用（工具按 agents 数组过滤）。
func TestSessionToolsBoundToMainagent(t *testing.T) {
	s := webshellTestServer(t)
	s.seedSessionTools()
	tools, err := s.m.pg.ListTools()
	if err != nil {
		t.Fatal(err)
	}
	find := func(key string) *db.Tool {
		for _, row := range tools {
			if row.Key == key {
				return row
			}
		}
		return nil
	}
	has := func(list []string, want string) bool {
		for _, v := range list {
			if v == want {
				return true
			}
		}
		return false
	}
	for _, key := range []string{"session_exec", "session_read", "session_write"} {
		row := find(key)
		if row == nil {
			t.Fatalf("工具 %s 未 seed", key)
		}
		if !has(row.Agents, "mainagent") {
			t.Fatalf("工具 %s 未绑定 mainagent（agents=%v）", key, row.Agents)
		}
		if !has(row.Agents, "worker") {
			t.Fatalf("工具 %s 丢了 worker 绑定（agents=%v）", key, row.Agents)
		}
	}
}

// PATCH 是部分更新：只发 name 时，remark/method/target_os/encoding 必须原样保留
// （曾经这里是"全量覆盖"，漏发一个字段就把它抹成空）。
func TestWebShellUpdateIsPartial(t *testing.T) {
	s := webshellTestServer(t)
	fake := newFakeShell(t)

	body := `{"name":"原名","url":"` + fake.URL + `","password":"pass","lang":"phpcmd",` +
		`"method":"POST","cmd_param":"","encoding":"gbk","target_os":"linux","remark":"保留我"}`
	w := retestRequest(s.webshellCreate, http.MethodPost, 0, body)
	if w.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body)
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	id := created.ID
	t.Cleanup(func() { _ = s.sessStore.Delete(context.Background(), id) })

	// 只改名（且不含 password → 不应触发重探）
	w = retestRequest(s.webshellUpdate, http.MethodPatch, id, `{"name":"新名"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", w.Code, w.Body)
	}
	w = retestRequest(s.webshellList, http.MethodGet, 0, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d", w.Code)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	for _, it := range list.Items {
		if int64(it["id"].(float64)) == id {
			row = it
		}
	}
	if row == nil {
		t.Fatal("列表里找不到刚建的马")
	}
	if row["name"] != "新名" {
		t.Fatalf("改名没生效: %v", row["name"])
	}
	for k, want := range map[string]any{
		"remark": "保留我", "method": "POST", "encoding": "gbk", "target_os": "linux", "lang": "phpcmd",
	} {
		if row[k] != want {
			t.Fatalf("部分更新把 %s 抹掉了：got %v want %v (row=%v)", k, row[k], want, row)
		}
	}
}
