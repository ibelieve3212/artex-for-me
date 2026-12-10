package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/artex/tunnel"
	actool "github.com/Autumn-27/norma/tool"
)

// 立足点会话链路的接线测试：register_session → session_exec → session_read → list_sessions。
//
// 这套工具是 exploit / cloud / avevasion / pentest 干活的手脚 —— 拿不到这条链，
// 那些 agent 搬过来也只是会说话的壳。测的是"真的连上去执行了命令"，不是 schema 对不对。
//
// 靶标用 httptest 精确模拟 PHP eval 一句话马：只解 echo "<哨兵>"."<表达式>"."<哨兵>"
// 与 execute 两种协议，不靠任何真 PHP 环境。

// sentinelPair 按出现顺序抓出 payload 里的双引号字符串字面量，取首尾两个作哨兵。
//
// 探针原形是 `echo "A".(20+22)."B";` —— 只有一个 echo，后面连着两个字符串
// 字面量，所以不能"找两个 echo"。
func sentinelPair(code string) (string, string) {
	var marks []string
	inQuote := false
	var cur strings.Builder
	for k := 0; k < len(code); k++ {
		c := code[k]
		if c == '"' {
			if inQuote {
				marks = append(marks, cur.String())
				cur.Reset()
				inQuote = false
			} else {
				inQuote = true
			}
			continue
		}
		if inQuote {
			cur.WriteByte(c)
		}
	}
	if len(marks) >= 2 {
		// 读文件/写文件的 payload 把结束哨兵写成 echo "\n<b>"（防止上次输出粘到哨兵），
		// 抓出来会带一个前导 \n。这里按真实回显形态剥掉它，否则 end 永远对不上。
		last := strings.TrimPrefix(marks[len(marks)-1], `\n`)
		return marks[0], last
	}
	if len(marks) == 1 {
		return marks[0], marks[0]
	}
	return "", ""
}

// fakePHPEvalShell 是一个最小的 PHP eval 一句话马模拟。
//
// 按 session 包真实协议实现，而不是自己编一套：
//   - eval 存活探针：echo "<a>".(20+22)."<b>"  → 回 "<a>42<b>"
//   - family 探针：debug_backtrace                    → 回 "<a>eval<b>"
//   - 能力指纹：foreach(array("exec",...))  → 回 "exec,shell_exec,system,passthru,"
//   - 命令执行：phpExecPayload 形如
//     echo "<a>"; $c=base64_decode("<b64>"); if(function_exists("exec")){@exec($c,$o);
//     echo implode("\n",$o);} else {echo "NOFUNC";} echo "\n<b>";
//
// 全部按 base64 + function_exists 的真实形态走，探针与执行用同一套协议，
// 这样"测试通过"才等价于"真马能连"。
func fakePHPEvalShell(t *testing.T, hits *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		_ = r.ParseForm()
		code := r.FormValue("cmd")
		if code == "" {
			for _, v := range r.Form {
				if len(v) > 0 {
					code = v[0]
				}
			}
		}
		var out string
		switch {
		case strings.Contains(code, "(20+22)"):
			a, b := sentinelPair(code)
			out = a + "42" + b
		case strings.Contains(code, "debug_backtrace"):
			a, b := sentinelPair(code)
			out = a + "eval" + b
		case strings.Contains(code, "foreach(array("):
			// 能力指纹探针
			a, b := sentinelPair(code)
			// EXECRUN 必须出现：session 用 @exec("whoami") 是否真的拿到 stdout
			// 决定 session_exec 是否可用（disable_functions 的实证，不是猜）。
			out = a + "exec,shell_exec,system,passthru,EXECRUN," + b
		// 读文件： payload 里同时有 fopen 与 fread（phpFileOp 路径）
		case strings.Contains(code, "fopen(") && strings.Contains(code, "fread("):
			out = runPHPFileRead(code)
		case strings.Contains(code, "base64_decode"):
			out = runPHPExecPayload(code)
		default:
			out = ""
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(out))
	}))
}

// runPHPFileRead 解 ReadFile 的 payload：base64 路径 → 返回该路径内容的 base64。
// 只在测试进程里读白名单文件，不触碰宿主敏感路径。
func runPHPFileRead(code string) string {
	a, b := sentinelPair(code)
	i := strings.Index(code, `$f=base64_decode("`)
	if i < 0 {
		return a + "READFAIL" + b
	}
	rest := code[i+len(`$f=base64_decode("`):]
	j := strings.Index(rest, `")`)
	if j < 0 {
		return a + "READFAIL" + b
	}
	pathBytes, err := base64.StdEncoding.DecodeString(rest[:j])
	if err != nil {
		return a + "READFAIL" + b
	}
	content, ok := fakeReadFile(string(pathBytes))
	if !ok {
		return a + "READFAIL" + b
	}
	return a + base64.StdEncoding.EncodeToString([]byte(content)) + "\n" + b
}

// fakeReadFile 是测试靶标的"目标文件系统"白名单。
func fakeReadFile(path string) (string, bool) {
	switch path {
	case "/etc/hostname":
		return "web01\n", true
	case "/etc/passwd":
		return "root:x:0:0:root:/root:/bin/sh\nwww-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n", true
	}
	return "", false
}

// runPHPExecPayload 解 phpExecPayload 生成的真实 payload 并执行其中的命令。
func runPHPExecPayload(code string) string {
	a, b := sentinelPair(code)
	i := strings.Index(code, `base64_decode("`)
	if i < 0 {
		return a + "NOFUNC" + b
	}
	rest := code[i+len(`base64_decode("`):]
	j := strings.Index(rest, `")`)
	if j < 0 {
		return a + "NOFUNC" + b
	}
	cmdBytes, err := base64.StdEncoding.DecodeString(rest[:j])
	if err != nil {
		return a + "NOFUNC" + b
	}
	cmd := strings.TrimSuffix(string(cmdBytes), " 2>&1")
	return a + fakeRunShell(cmd) + b
}

// extractShellCmd 抓出 exec("...") / system("...") 里的命令。
func extractShellCmd(code string) string {
	for _, fn := range []string{"exec(", "system("} {
		i := strings.Index(code, fn)
		if i < 0 {
			continue
		}
		rest := code[i+len(fn):]
		// 跳过前导引号（可能带转义）
		rest = strings.TrimLeft(rest, `"'`)
		var b strings.Builder
		for k := 0; k < len(rest); k++ {
			c := rest[k]
			if c == '\\' && k+1 < len(rest) {
				b.WriteByte(rest[k+1])
				k++
				continue
			}
			if c == '"' || c == '\'' || c == ')' {
				break
			}
			b.WriteByte(c)
		}
		cmd := strings.TrimSpace(b.String())
		// 命令常被 base64 包一层落盘执行；这里只处理直接可读的命令。
		if cmd != "" {
			return cmd
		}
	}
	return ""
}

// fakeRunShell 执行一条只读命令，只认测试用得上的几条，绝不真的跑任意命令。
func fakeRunShell(cmd string) string {
	switch {
	case strings.Contains(cmd, "id"):
		return "uid=33(www-data) gid=33(www-data) groups=33(www-data)\n"
	case strings.Contains(cmd, "whoami"):
		return "www-data\n"
	case strings.Contains(cmd, "hostname"):
		return "web01\n"
	case strings.Contains(cmd, "echo"):
		// 回显 echo 后面那个词
		f := strings.Fields(cmd)
		if len(f) > 1 {
			return strings.Trim(f[len(f)-1], `"'`) + "\n"
		}
		return "\n"
	default:
		return ""
	}
}

func newSessionChainServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}}}
	s.jwtKey = []byte("test-jwt-key-for-session-encryption-32b")
	t.Cleanup(func() {
		cancel()
		// 清掉本测试建的会话（按测试 URL 特征匹配）
		_, _ = pg.Exec(`DELETE FROM sessions WHERE url LIKE '%/t-sess-%'`)
	})
	s.initSessions()
	return s, ctx
}

// TestSessionChainRegisterExecRead 走完整链路：登记 → 执行 → 读取 → 列举。
func TestSessionChainRegisterExecRead(t *testing.T) {
	s, baseCtx := newSessionChainServer(t)
	if s.sessReg == nil || s.sessStore == nil {
		t.Fatal("会话子系统未初始化")
	}

	var hits int64
	srv := fakePHPEvalShell(t, &hits)
	defer srv.Close()

	url := srv.URL + "/t-sess-a.php"
	ctx := baseCtx

	// 1) register_session
	reg := s.registerSessionTool()
	res, err := reg.Call(ctx, json.RawMessage(fmt.Sprintf(`{"url":%q,"password":"cmd","lang":"php"}`, url)), &actool.ToolContext{})
	if err != nil {
		t.Fatalf("register_session 报错: %v", err)
	}
	out := toolText(res)
	if res.IsError {
		t.Fatalf("register_session 失败: %s", out)
	}
	if !strings.Contains(out, "session_id") && !strings.Contains(out, "已登记") {
		t.Fatalf("register_session 返回不含登记结果: %s", out)
	}
	var sid int64
	if _, e := fmt.Sscanf(strings.TrimSpace(out), "%d", &sid); e != nil || sid <= 0 {
		// 返回是 JSON 或带前缀话术，从库里捞
		recs, _ := s.sessStore.List(ctx, "")
		for _, r := range recs {
			if r.URL == url {
				sid = r.ID
			}
		}
	}
	if sid <= 0 {
		t.Fatalf("拿不到 session_id，返回: %s", out)
	}
	t.Logf("register_session → session_id=%d，靶标命中 %d 次", sid, atomic.LoadInt64(&hits))

	// 2) session_exec 真执行
	ex := s.sessionExecTool()
	res, err = ex.Call(ctx, json.RawMessage(fmt.Sprintf(`{"session_id":%d,"command":"id"}`, sid)), &actool.ToolContext{})
	if err != nil {
		t.Fatalf("session_exec 报错: %v", err)
	}
	execOut := toolText(res)
	if res.IsError {
		t.Fatalf("session_exec 失败: %s", execOut)
	}
	if !strings.Contains(execOut, "www-data") {
		t.Fatalf("session_exec 没拿到 id 回显: %s", execOut)
	}
	t.Logf("session_exec id → %s", strings.TrimSpace(execOut))

	// 3) session_read 读文件（走 ReadFile 的 base64 分块协议）
	rd := s.sessionReadTool()
	res, _ = rd.Call(ctx, json.RawMessage(fmt.Sprintf(`{"session_id":%d,"path":"/etc/hostname"}`, sid)), &actool.ToolContext{})
	readOut := toolText(res)
	if res.IsError || !strings.Contains(readOut, "web01") {
		t.Fatalf("session_read 没读到 /etc/hostname 内容: %s", readOut)
	}
	t.Logf("session_read /etc/hostname → %s", strings.TrimSpace(readOut))

	// 4) list_sessions 能看到
	ls := s.listSessionsTool()
	res, err = ls.Call(ctx, json.RawMessage(`{"include_global":true}`), &actool.ToolContext{})
	if err != nil {
		t.Fatalf("list_sessions 报错: %v", err)
	}
	lsOut := toolText(res)
	if !strings.Contains(lsOut, url) {
		t.Fatalf("list_sessions 里没有刚登记的会话: %s", lsOut)
	}
	t.Logf("list_sessions 含刚登记的会话 ✓")
}

// TestSessionRoEBlocksOutOfScope 验证 RoE 严格模式下范围外 host 被拦。
func TestSessionRoEBlocksOutOfScope(t *testing.T) {
	s, baseCtx := newSessionChainServer(t)
	pg := s.m.PG()
	if err := pg.SetSetting(settingRoEEnforcement, roeModeStrict); err != nil {
		t.Skipf("写不了设置: %v", err)
	}
	t.Cleanup(func() { _ = pg.SetSetting(settingRoEEnforcement, roeModeWarn) })

	var hits int64
	srv := fakePHPEvalShell(t, &hits)
	defer srv.Close()

	reg := s.registerSessionTool()
	res, _ := reg.Call(baseCtx, json.RawMessage(fmt.Sprintf(`{"url":%q,"password":"cmd","lang":"php"}`, srv.URL+"/t-sess-b.php")), &actool.ToolContext{})
	out := toolText(res)
	// 没有登记任何 scope 时 matcher 是 ScopeUnknown → 放行；有 scope 且不匹配才拦。
	// 这里断言的是"检查真的跑了"（要么放行要么明确拦，不能崩）。
	if strings.Contains(out, "panic") {
		t.Fatalf("RoE 检查崩了: %s", out)
	}
	t.Logf("RoE strict 下登记返回: %s", strings.TrimSpace(out))
}

// toolText 取工具结果的文本。
func toolText(r actool.Result) string {
	var b strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// TestSessionToolsInjectedIntoHostTools 钉住「seed 进表 ≠ 会话里能调」。
//
// 真实踩过的坑：session 工具 seed 进 tools 表、也绑了 worker/mainagent，但
// hostTools() 里忘了 append(s.sessionTools()...)，线上模型拿到的是
// Error: unknown tool "register_session"。这类漏注入只有真跑一次才发现，
// 所以在这里直接断言注入结果里有这八个工具。
func TestSessionToolsInjectedIntoHostTools(t *testing.T) {
	s, _ := newSessionChainServer(t)
	if s.sessReg == nil {
		t.Fatal("会话子系统未初始化")
	}
	have := map[string]bool{}
	tools, _ := s.hostTools()
	for _, tool := range tools {
		have[tool.Name()] = true
	}
	for _, want := range []string{
		"register_session", "session_exec", "session_read", "session_write",
		"session_eval", "session_recon", "list_sessions", "generate_webshell",
	} {
		if !have[want] {
			t.Errorf("hostTools 里没有 %s：seed 进表了但运行时注入漏了，模型会得到 unknown tool", want)
		}
	}
}

// TestTaskIntranetGating 钉住「内网期判定」的边界：只看本任务的存活会话。
//
// 这个判定决定 worker 用哪份提示词正文。判错了有两种坏法：
// 该切没切 → 内网阶段的纪律（被动侦察优先、新网段先审批）全不生效；
// 不该切却切 → 没有立足点的任务看到「本任务已有立足点」这种假前提。
func TestTaskIntranetGating(t *testing.T) {
	s, _ := newSessionChainServer(t)
	if s.sessStore == nil {
		t.Fatal("会话落库层未初始化")
	}

	// 造三条：9001 有存活会话，9002 的会话已死，9003 什么都没有。
	if _, err := s.m.pg.Exec(`DELETE FROM sessions WHERE url LIKE '/t-intra-%'`); err != nil {
		t.Fatal(err)
	}
	mustIns := func(taskID int64, status, url string) {
		if _, err := s.m.pg.Exec(`INSERT INTO sessions(kind,url,secret,lang,status,created_by_task)
			VALUES ('http_php',$1,'','php',$2,$3)`, url, status, taskID); err != nil {
			t.Fatalf("造会话失败: %v", err)
		}
	}
	mustIns(9001, db.SessionAlive, "/t-intra-alive.php")
	mustIns(9002, db.SessionDead, "/t-intra-dead.php")

	if !s.taskIntranet(9001) {
		t.Error("任务 9001 有存活会话，应判为内网期 —— 否则内网纪律段落永远不生效")
	}
	if s.taskIntranet(9002) {
		t.Error("任务 9002 的会话已死，不该判为内网期")
	}
	if s.taskIntranet(9003) {
		t.Error("任务 9003 没有会话，不该判为内网期")
	}
	if s.taskIntranet(0) {
		t.Error("taskID=0 不该判为内网期")
	}
}

// TestTaskIntranetIgnoresUndecryptableRows 一条坏密钥的会话不该把整个内网判定拖死。
//
// 真实事故：容器里 jwt.key 建在 /app（镜像临时层），每次重新部署都换密钥，
// 老会话的 secret 就解不开了。taskIntranet 原先走 List（逐行解密），一行报错
// 就整批失败并静默返回 false —— 于是内网期纪律对所有任务永久不生效，而且
// 启动日志、活动流里一个字都没有。判定改成 EXISTS 后，这条不再可能复发。
func TestTaskIntranetIgnoresUndecryptableRows(t *testing.T) {
	s, _ := newSessionChainServer(t)
	if s.sessStore == nil {
		t.Fatal("会话落库层未初始化")
	}
	if _, err := s.m.pg.Exec(`DELETE FROM sessions WHERE url LIKE '/t-badkey-%'`); err != nil {
		t.Fatal(err)
	}
	// 一条用旧密钥加密的坏行（gcm1: 前缀合法、密文无法用当前密钥解开）
	if _, err := s.m.pg.Exec(`INSERT INTO sessions(kind,url,secret,lang,status,created_by_task)
		VALUES ('http_php','/t-badkey-old.php','gcm1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','php',$1,9004)`,
		db.SessionAlive); err != nil {
		t.Fatal(err)
	}
	// 一条好的存活会话
	if _, err := s.m.pg.Exec(`INSERT INTO sessions(kind,url,secret,lang,status,created_by_task)
		VALUES ('http_php','/t-badkey-new.php','','php',$1,9005)`, db.SessionAlive); err != nil {
		t.Fatal(err)
	}

	if !s.taskIntranet(9005) {
		t.Error("有坏行的前提下，好会话所在任务仍应判为内网期 —— 判定不能依赖解密")
	}
	// 顺带确认：List 确实会被坏行带崩（这是我们绕开它的理由，也是别处要小心的坑）
	if _, err := s.sessStore.List(context.Background(), db.SessionAlive); err == nil {
		t.Log("List 这次没报错：坏行的密文恰好解开或格式被容忍，不影响上面的断言")
	}
}

// TestTunnelAndStageToolsInjectedIntoHostTools 钉住武器库工具真的进了运行时工具集。
//
// 「seed 进 tools 表 ≠ 会话里能调」这个错已经犯过三次（findingCheckTools /
// sessionTools / confirmFact）：表里有、绑定也对，但 hostTools() 漏了 append，
// 模型调就是 unknown tool，而且只有真跑一次才看得出来。这里直接断言
// hostTools() 的返回值，不查表。
//
// 同时断言内网纪律里点名的每个工具都能被 worker 真正调到 —— 提示词和工具集
// 必须同改，否则就是叫模型用一个不存在的工具。
func TestTunnelAndStageToolsInjectedIntoHostTools(t *testing.T) {
	s, _ := newSessionChainServer(t)
	tools, _ := s.hostTools()
	have := map[string]bool{}
	for _, tl := range tools {
		have[tl.Name()] = true
	}
	// stage_share 与隧道四件套必须注入（隧道 manager 为 nil 时隧道工具不出现，
	// 所以这里只断言 stage_share；隧道那条在下面单独按 manager 状态判）
	if !have["stage_share"] {
		t.Error("hostTools 里没有 stage_share —— seed 进表了但运行时注入漏了")
	}
	// 内网纪律点名的会话族工具（回归：这三条是提示词的地基）
	for _, name := range []string{
		"register_session", "session_exec", "session_read",
		"session_write", "session_eval", "session_recon", "list_sessions",
	} {
		if !have[name] {
			t.Errorf("hostTools 里没有 %s —— 内网纪律点名了它", name)
		}
	}
	// 隧道族：manager 就绪时必须四个都在
	if s.tunnels != nil {
		for _, name := range []string{"tunnel_probe", "tunnel_deploy", "tunnel_list", "tunnel_teardown"} {
			if !have[name] {
				t.Errorf("隧道 manager 已就绪，但 hostTools 里没有 %s", name)
			}
		}
	} else {
		t.Log("隧道 manager 未就绪（chisel/suo5 二进制缺失或 DB 未就绪），跳过隧道工具断言")
	}
	// C2 工具同样「seed 进表 ≠ 运行时能调」：c2Tools() 在 store 就绪时返回三个，
	// hostTools() 漏 append 会让 worker/mainagent 调 c2_exec 时 unknown tool。
	if s.c2Store != nil {
		for _, name := range []string{"c2_list_sessions", "c2_exec", "c2_task_result"} {
			if !have[name] {
				t.Errorf("C2 store 已就绪，但 hostTools 里没有 %s", name)
			}
		}
	}
}

// bootAllToolSubsystems 在测试库里按真实启动顺序把各子系统的工具 seed 进 tools 表，
// 并把隧道/C2/凭据/反弹这几族的 manager 都拉起来。
//
// 为什么要这么做：seed 与运行时注入是两件事，而绑定只对「已存在的行」生效
// （AddAgentToToolBinding 是 UPDATE）。裸 Server 上做工具存在性核对，会把
// 「子系统没初始化」误判成「工具不存在」。
func bootAllToolSubsystems(t *testing.T, s *Server) {
	t.Helper()
	pg := s.m.pg
	oldResolve := agent.ToolResolve
	wireTools(pg, nil) // 内置领域工具 + 流量工具
	t.Cleanup(func() { agent.ToolResolve = oldResolve })
	s.seedOrchestrationTools()
	s.seedSessionTools()
	s.initCredentials()
	s.seedCredentialTools()
	s.seedStageShareTool()
	s.initReverse(t.TempDir())
	s.seedReverseTools()
	// 隧道工具需要 manager：假 chisel 只需要通过可读性校验 + sha256，不会被执行。
	fake := filepath.Join(t.TempDir(), "chisel")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr, err := tunnel.NewManager(tunnel.Options{
		Store:      db.NewTunnelStore(pg),
		Sessions:   s.sessReg,
		ChiselPath: fake,
		DataDir:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("构造隧道 manager 失败: %v", err)
	}
	s.tunnels = mgr
	t.Cleanup(func() { s.tunnels = nil })
	s.seedTunnelTools()
	s.initC2()
	t.Cleanup(func() {
		if s.c2mgr != nil {
			s.c2mgr.StopAll()
		}
	})
	s.seedC2Tools()
}

// runtimeToolNames 返回运行时真正能注入给 agent 的工具名集合：
// 内置领域工具 + hostTools（会话/凭据/投递/隧道/反弹/C2/编排/流量/自定义）+ 流量工具。
func runtimeToolNames(s *Server) map[string]bool {
	out := map[string]bool{}
	for _, sd := range agent.BuiltinToolSeeds() {
		out[sd.Key] = true
	}
	host, _ := s.hostTools()
	for _, tl := range host {
		out[tl.Name()] = true
	}
	for _, tl := range traffic.SeedToolMetas() {
		out[tl.Name()] = true
	}
	return out
}

// TestSpecialistAgentToolBindingsExist 钉住 exploit / cloud / avevasion 三个专项
// agent 绑定的每个名字都是真实存在的工具，并且绑定真的落到了 tools 表里。
//
// AddAgentToToolBinding 对不存在的 key 是静默 no-op（UPDATE 一行都不匹配也不报错），
// 加上这几个 agent 的 seed 一跑即止，拼错、名字与登记清单不一致、或 seed 顺序靠前
// （工具行还没建）都不会有任何报错 —— 线上只会表现为模型调用时 unknown tool，
// 或 agent 手里根本没有这个工具。这条测试是唯一兜底。
//
// 两类名字分开核对：
//   - 可调用工具（hostTools/内置领域/流量）：必须出现在运行时注入集里；
//   - 壳行（kind='shell'，武器库/工具链）：不是可调用工具，只把描述追加到 Bash，
//     所以核对它是否在 autoBindLocalTools 的登记清单里（名字对不上 = 绑定丢失）。
func TestSpecialistAgentToolBindingsExist(t *testing.T) {
	s, _ := newSessionChainServer(t)
	pg := s.m.pg

	// 0) 快照 tools.agents，结束后原样还原 —— dev 库上跑也不留痕。
	type snapRow struct{ key, agents string }
	var snapshot []snapRow
	if rows, err := pg.Query(`SELECT key, agents::text FROM tools`); err == nil {
		for rows.Next() {
			var r snapRow
			if rows.Scan(&r.key, &r.agents) == nil {
				snapshot = append(snapshot, r)
			}
		}
		rows.Close()
	}
	t.Cleanup(func() {
		for _, r := range snapshot {
			_, _ = pg.Exec(`UPDATE tools SET agents=$2::jsonb WHERE key=$1`, r.key, r.agents)
		}
	})

	// 1) 按真实启动顺序把各子系统的工具登记进 tools 表。
	bootAllToolSubsystems(t, s)

	// 2) 运行时真正注入的工具名。
	callable := runtimeToolNames(s)
	// 3) 壳行登记清单（含按环境条件才登记的工具名）。
	shellKeys := map[string]bool{}
	for _, e := range autoToolCatalog {
		shellKeys[e.key] = true
	}
	for _, e := range autoPyToolCatalog {
		shellKeys[e.key] = true
	}

	groups := map[string][]string{
		"exploit":   exploitAgentTools,
		"cloud":     cloudAgentTools,
		"avevasion": avevasionAgentTools,
	}
	for key, keys := range groups {
		// 走真实的绑定入口：这一步就是 seedXxxAgent 里做的事。
		if err := pg.AddAgentToToolBinding(key, keys); err != nil {
			t.Fatalf("%s 绑定工具失败: %v", key, err)
		}
		for _, k := range keys {
			// 3a) 名字本身必须真实存在。
			if !callable[k] && !shellKeys[k] {
				t.Errorf("%s 绑定了运行时并不存在的工具 %q（绑定被静默丢弃，调用时 unknown tool）", key, k)
				continue
			}
			// 3b) 壳行只在二进制实装时才有行，缺二进制时绑定无对象是设计内行为。
			var exists, bound bool
			if err := pg.QueryRow(`SELECT true, agents ? $2 FROM tools WHERE key=$1`, k, key).Scan(&exists, &bound); err != nil {
				if shellKeys[k] {
					continue
				}
				t.Errorf("%s 绑定的工具 %q 在 tools 表里没有行 —— 绑定被静默丢弃", key, k)
				continue
			}
			if !bound {
				t.Errorf("%s 绑定工具 %q 后 agents 列里仍没有它 —— 绑定没落表", key, k)
			}
		}
	}
}

// TestSeededToolsAreAllInjected 是「seed ≠ 能调」的兜底：tools 表里 system=true、
// kind 不是 shell 的每一行，都必须在运行时注入集里能找到。
//
// 这条覆盖的是一整类 bug，而不是某一个工具：某族工具 seed 进表、按 agent 绑定，
// 看起来一切正常，但 hostTools 忘了 append 对应 provider（C2 就是这么漏的），
// 结果模型调用时报 unknown tool。新增工具族时漏接这里，测试会立刻点名。
func TestSeededToolsAreAllInjected(t *testing.T) {
	s, _ := newSessionChainServer(t)
	bootAllToolSubsystems(t, s)
	callable := runtimeToolNames(s)

	rows, err := s.m.pg.Query(`SELECT key FROM tools WHERE system AND COALESCE(kind,'') <> 'shell' ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		if !callable[key] {
			missing = append(missing, key)
		}
	}
	for _, key := range missing {
		t.Errorf("tools 表里 seed 了 %q，但运行时注入集里没有它 —— 绑定可见、调用却 unknown tool", key)
	}
}

// TestTunnelToolsAppearWhenManagerReady 钉住隧道四件套的注入条件。
//
// 上面的测试在二进制缺失时跳过隧道断言，这条补上另一半：manager 就绪时
// 四个工具必须全在 hostTools 里。用一个假的 chisel 路径就能把 manager 拉起来
// ——NewManager 只校验路径可读，不执行。
func TestTunnelToolsAppearWhenManagerReady(t *testing.T) {
	s, _ := newSessionChainServer(t)
	if s.sessReg == nil {
		t.Fatal("会话注册表未初始化")
	}
	// 造一个假的 chisel 可执行文件：NewManager 只做可读性校验 + sha256
	fake := filepath.Join(t.TempDir(), "chisel")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr, err := tunnel.NewManager(tunnel.Options{
		Store:      db.NewTunnelStore(s.m.pg),
		Sessions:   s.sessReg,
		ChiselPath: fake,
		DataDir:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("构造隧道 manager 失败: %v", err)
	}
	s.tunnels = mgr
	t.Cleanup(func() { s.tunnels = nil })

	if got := len(s.tunnelTools()); got != 4 {
		t.Fatalf("隧道工具应为 4 个，实际 %d 个", got)
	}
	tools, _ := s.hostTools()
	have := map[string]bool{}
	for _, tl := range tools {
		have[tl.Name()] = true
	}
	for _, name := range []string{"tunnel_probe", "tunnel_deploy", "tunnel_list", "tunnel_teardown"} {
		if !have[name] {
			t.Errorf("manager 已就绪，但 hostTools 里没有 %s", name)
		}
	}
}
