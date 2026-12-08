package tunnel

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestPlanCommandsAcceptedByRealChisel 用真实 chisel 二进制验证 plan.go 拼出的
// 命令行与 authfile 能被接受 —— 这是纯单测证明不了的：参数顺序、authfile 的
// JSON 结构、--keepalive 的位置任何一处错了，客户端都会秒退。
//
// 依赖 ARTEX_CHISEL_TEST_BIN 指向一个可执行的 chisel；未设置则跳过（CI 没有）。
func TestPlanCommandsAcceptedByRealChisel(t *testing.T) {
	bin := os.Getenv("ARTEX_CHISEL_TEST_BIN")
	if bin == "" {
		t.Skip("未设置 ARTEX_CHISEL_TEST_BIN，跳过真实 chisel 校验")
	}
	dir := t.TempDir()
	used := map[int]bool{}
	p, err := PlanSocks(&PlanOpts{
		TaskID: 1, ViaSessionID: 1,
		CallbackHost: "127.0.0.1",
		PortMin:      20100, PortMax: 20200,
		UsedPorts:  used,
		CanListen:  func(int) bool { return true },
		DataDir:    dir,
		VerifyAddr: "127.0.0.1:19999",
	})
	if err != nil {
		t.Fatalf("PlanSocks: %v", err)
	}
	// authfile 必须是 plan.go 生成的那份
	if err := os.WriteFile(p.AuthFile, []byte(p.AuthfileContent()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("authfile = %s", p.AuthfileContent())

	// 1) server 必须能起来并进入监听（参数错会立刻退出）
	srv := exec.Command(bin, p.ServerArgs...)
	srv.Dir = dir
	srvLog, _ := os.Create(filepath.Join(dir, "srv.log"))
	srv.Stdout, srv.Stderr = srvLog, srvLog
	if err := srv.Start(); err != nil {
		t.Fatalf("server 起不来: %v", err)
	}
	// Windows 上不关句柄 TempDir 清理会失败（进程还持有文件）
	defer func() { _ = srv.Process.Kill(); _, _ = srv.Process.Wait(); _ = srvLog.Close() }()

	// 2) client 必须能连上（参数错会秒退，日志里有 "Failed to decode remote"）
	cli := exec.Command(bin, p.ClientArgs...)
	cli.Dir = dir
	cli.Env = append(os.Environ(), "AUTH="+p.AuthUser+":"+p.AuthPass)
	cliLog, _ := os.Create(filepath.Join(dir, "cli.log"))
	cli.Stdout, cli.Stderr = cliLog, cliLog
	if err := cli.Start(); err != nil {
		t.Fatalf("client 起不来: %v", err)
	}
	defer func() { _ = cli.Process.Kill(); _, _ = cli.Process.Wait(); _ = cliLog.Close() }()

	// 3) socks 入口必须真的开始监听
	if err := waitPortReal("127.0.0.1", p.SocksPort, 15*time.Second); err != nil {
		b1, _ := os.ReadFile(filepath.Join(dir, "srv.log"))
		b2, _ := os.ReadFile(filepath.Join(dir, "cli.log"))
		t.Fatalf("socks 口 %d 没起来: %v\n--- server ---\n%s\n--- client ---\n%s",
			p.SocksPort, err, b1, b2)
	}
	fmt.Printf("REAL_CHISEL_OK socks=%s platform=%s\n", strconv.Itoa(p.SocksPort), p.PlatformAddr)
}

// waitPortReal 轮询直到端口可连（chisel client 连上后 server 才开始监听 socks 口）。
func waitPortReal(host string, port int, d time.Duration) error {
	deadline := time.Now().Add(d)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s 在 %v 内未开始监听", addr, d)
}

// TestSuo5ArgsAcceptedByRealSuo5 用真实 suo5 二进制校验 Suo5Args 拼出的参数。
//
// 与 chisel 那条同理：suo5 的 flag 名（-t/-l/--auth）和取值形态是外部契约，
// 单测只能证明我们自己拼得一致，证明不了 suo5 认。这里把 -h 的输出与参数
// 对一遍，再把 --help 里缺的 flag 直接判失败 —— 上游改 flag 名时会红。
func TestSuo5ArgsAcceptedByRealSuo5(t *testing.T) {
	bin := os.Getenv("ARTEX_SUO5_TEST_BIN")
	if bin == "" {
		t.Skip("未设置 ARTEX_SUO5_TEST_BIN，跳过真实 suo5 校验")
	}
	out, err := exec.Command(bin, "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("suo5 --help 失败: %v", err)
	}
	help := string(out)
	// Suo5Args 用到的每个 flag 必须在 --help 里出现
	for _, flag := range []string{"--target", "-t", "--listen", "-l", "--auth"} {
		if !strings.Contains(help, flag) {
			t.Errorf("suo5 --help 里没有 %s —— Suo5Args 拼的参数会被拒", flag)
		}
	}
	args := Suo5Args("http://127.0.0.1:18095/suo5.php", 20201, "u", "p")
	t.Logf("Suo5Args = %v", args)
	// 用一个必然连不上的 target 起一次：suo5 应当先解析参数再报连接失败，
	// 参数不合法时会立刻报 flag 错而不是连接错。
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "SUO5_NOCOLOR=1")
	done := make(chan struct{})
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		t.Fatalf("suo5 起不来: %v", err)
	}
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		_ = cmd.Process.Kill()
	}
	got := buf.String()
	if strings.Contains(got, "flag provided but not defined") || strings.Contains(got, "Incorrect Usage") {
		t.Fatalf("suo5 拒绝了参数: %s", got)
	}
	t.Logf("suo5 输出片段: %.200s", got)
}
