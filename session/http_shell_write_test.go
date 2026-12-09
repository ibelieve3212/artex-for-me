package session

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeShShell 模拟一个「命令回显型」webshell（JSP/ASPX 那一档）。
//
// execSh 的契约是：POST 一条 `echo <START>; <cmd> 2>&1; echo <END>`，
// 目标原样执行后把 START..END 之间的输出回显回来。所以假马要做的是：
// 取出包装层自己的 START/END、按 pathOK 模拟内层成败哨兵、拼回显。
func fakeShShell(t *testing.T, pathOK bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if i := strings.Index(body, "="); i >= 0 {
			body = body[i+1:]
		}
		// 真马收到的也是 URL 编码的表单值（空格是 +，分号是 %3B），
		// 假马必须解一次再解析，否则前缀判断永远对不上。
		if dec, derr := url.QueryUnescape(body); derr == nil {
			body = dec
		}
		// 外层包装形如：echo <START>; <cmd> 2>&1; echo <END>
		if !strings.HasPrefix(body, "echo ") {
			_, _ = w.Write([]byte("ok"))
			return
		}
		rest := body[len("echo "):]
		semi := strings.Index(rest, ";")
		if semi < 0 {
			_, _ = w.Write([]byte("ok"))
			return
		}
		start := strings.TrimSpace(rest[:semi])
		lastEcho := strings.LastIndex(rest, "echo ")
		end := strings.TrimSpace(rest[lastEcho+len("echo "):])

		// 内层命令里带 "<S>OK<E> || echo <S>FAIL<E>" 形态的成败哨兵。
		inner := ""
		for _, seg := range strings.Split(rest, ";") {
			seg = strings.TrimSpace(seg)
			if strings.Contains(seg, "base64 -d") {
				inner = seg
				break
			}
		}
		verdict := ""
		if inner != "" {
			if pathOK {
				verdict = "\n" + boolSentinel(inner, "OK")
			} else {
				verdict = "\nsh: cannot create: No such file or directory\n" + boolSentinel(inner, "FAIL")
			}
		}
		_, _ = w.Write([]byte(start + verdict + end))
	}))
}

// boolSentinel 从内层命令里取 "<S>OK<E>" 或 "<S>FAIL<E>" 这一项并原样返回。
func boolSentinel(cmd, want string) string {
	for _, seg := range strings.Split(cmd, "||") {
		seg = strings.TrimSpace(seg)
		if !strings.Contains(seg, "echo ") || !strings.Contains(seg, want) {
			continue
		}
		i := strings.Index(seg, "echo ")
		return strings.TrimSpace(seg[i+len("echo "):])
	}
	return ""
}

// TestWriteFileShLoudFailure 验证 JSP 写入失败不再静默。
//
// 旧实现只靠 execSh 的包装层哨兵判断成败：目录不存在时 sh 报
// "No such file or directory"，但两层哨兵齐全，于是 writeFileSh 返回 nil，
// 上层以为写成了，接着去 probe payload URL 拿 404，排查方向被带到
// 「写入目录与 URL 不同根」。（PHP 那档一直有 WRITEOK/WRITEFAIL，JSP 这档是漏的。）
func TestWriteFileShLoudFailure(t *testing.T) {
	srv := fakeShShell(t, false)
	defer srv.Close()

	s, nerr := NewHTTPShell(srv.URL, "cmd", "jsp")
	if nerr != nil {
		t.Fatalf("构造 HTTPShell 失败: %v", nerr)
	}
	err := s.writeFileSh(context.Background(), "/nope/dir/x.jsp", []byte("hello"))
	if err == nil {
		t.Fatal("目录不可写时必须返回错误（旧实现这里静默成功）")
	}
	if !strings.Contains(err.Error(), "写入失败") {
		t.Fatalf("错误文案应点明写入失败，实际： %v", err)
	}
	if !strings.Contains(err.Error(), "/nope/dir/x.jsp") {
		t.Fatalf("错误应包含目标路径便于排查，实际： %v", err)
	}
}

// TestWriteFileShSuccess 正常路径不能被新哨兵判死。
func TestWriteFileShSuccess(t *testing.T) {
	srv := fakeShShell(t, true)
	defer srv.Close()

	s, nerr := NewHTTPShell(srv.URL, "cmd", "jsp")
	if nerr != nil {
		t.Fatalf("构造 HTTPShell 失败: %v", nerr)
	}
	if err := s.writeFileSh(context.Background(), "/var/www/html/x.jsp", []byte("hello")); err != nil {
		t.Fatalf("正常写入不应报错，实际： %v", err)
	}
}
