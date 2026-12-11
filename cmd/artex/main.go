// Command artex runs the ARTEX backend: the dual SQLite graph stores,
// the event-driven exploration engine, and the JSON HTTP API consumed by the
// shadcn/ui frontend.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/kb"
	"github.com/Autumn-27/artex/selfupdate"
	"github.com/Autumn-27/artex/server"
)

// version is the build version, injected at release time via
// -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
var version = "dev"

const banner = `
    _    ____ _____ _______  __
   / \  |  _ \_   _| ____\ \/ /
  / _ \ | |_) || | |  _|  \  /
 / ___ \|  _ < | | | |___ /  \
/_/   \_\_| \_\|_| |_____/_/\_\
`

// printBanner writes the startup banner + version/runtime info to stdout.
func printBanner(addr string) {
	fmt.Print(banner)
	fmt.Println("  AI 自主渗透测试系统")
	fmt.Printf("  版本 %s  ·  %s/%s  ·  %s  ·  监听 %s\n\n",
		version, runtime.GOOS, runtime.GOARCH, runtime.Version(), addr)
}

// main only maps run's result onto the process exit code. The exit code is part
// of the update protocol — the supervising start script reads it to decide
// whether to relaunch us (see selfupdate.ExitRestart) — so the body has to live
// in a function that can *return* rather than os.Exit past its own defers.
func main() {
	os.Exit(run())
}

func run() int {
	// 子命令在 flag 解析之前拦：`artex doctor` 的 -addr/-data 与主程序同名但语义
	// 不同（分别是「门控判定用的监听地址」与「预检的数据目录」），混在一起解析
	// 会让两边都变模糊。
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		return runDoctor(os.Args[2:])
	}
	// `artex import-findings`：把导出的汇总 Markdown 灌回 findings 表。
	// 同样在 flag 解析之前拦 —— 它的 -file/-dsn 与主程序同名参数语义不同，
	// 且导入是短命命令，不该顺手去起服务器、绑端口、跑 selfupdate。
	if len(os.Args) > 1 && os.Args[1] == "import-findings" {
		return runImportFindings(os.Args[2:])
	}

	var (
		addr    = flag.String("addr", ":8787", "HTTP listen address")
		dataDir = flag.String("data", filepath.Join(config.BaseDir(), "data"), "data directory for SQLite stores (default: data/ next to the executable)")
		proxy   = flag.String("proxy", "127.0.0.1:8788", "traffic recording proxy address (empty to disable)")
	)
	flag.Parse()

	// hand the build version to the server package so GET /api/health can report it
	// to the frontend top bar.
	server.BuildVersion = version

	printBanner(*addr)

	// capture backend logs into the in-memory sink (still to stderr) so the /logs
	// page can show a live log stream. Do this first, to catch startup logs too.
	server.StartLogCapture()

	// 可选调试端口（默认关闭）：ARTEX_PPROF=1 时在 127.0.0.1:6060 暴露 pprof，
	// 用来回答「CPU 花在哪」。见 pprof.go。
	startPprof()

	// Self-update bootstrap: swap in a staged binary, or count a post-swap boot
	// attempt and roll back if the new build keeps dying. Must run before we open
	// the stores or bind a port — this may end with "exit and let the start script
	// relaunch me", and there is no point paying for either first.
	action, upState := selfupdate.Bootstrap()
	server.SetBootUpdateState(upState)
	if action == selfupdate.Restart {
		return selfupdate.ExitRestart
	}

	// surface which config file the binary reads (absolute, so `go run`'s relative
	// "config.json" — resolved against the CWD — is unambiguous).
	cfgPath := config.Path()
	if abs, e := filepath.Abs(cfgPath); e == nil {
		cfgPath = abs
	}
	if _, e := os.Stat(cfgPath); e == nil {
		log.Printf("[config] 配置文件: %s", cfgPath)
	} else {
		log.Printf("[config] 配置文件: %s (不存在 — 将仅尝试环境变量 ARTEX_PG_DSN)", cfgPath)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, shutdown := shutdownContext(sigCtx)
	defer shutdown(agent.AbortShutdown)

	mgr, err := server.NewManager(*dataDir, *proxy)
	if err != nil {
		log.Fatalf("open stores: %v", err)
	}
	defer mgr.Close()

	// Surviving this long means a freshly swapped-in build actually works, so drop
	// the upgrade marker and stop counting attempts. Until it fires, every boot
	// increments the count and a build that keeps dying gets rolled back.
	settle := time.AfterFunc(selfupdate.SettleDelay, selfupdate.Settle)
	defer settle.Stop()

	skillDir := config.SkillDir()
	if abs, err := filepath.Abs(skillDir); err == nil {
		skillDir = abs
	}
	log.Printf("[config] skill 目录: %s", skillDir)
	// jwt.key 目录必须落在持久卷上：它同时是 JWT 签名密钥和会话/凭据 secret 的
	// 加密密钥，跟着容器临时层走的话每次重新部署都换密钥，已存密文全部解不开。
	keyDir := config.KeyDir(*dataDir)
	if abs, err := filepath.Abs(keyDir); err == nil {
		keyDir = abs
	}
	log.Printf("[config] 密钥目录: %s", keyDir)
	srv := server.New(ctx, mgr, skillDir, *dataDir, keyDir)
	// 暂存下载 URL 的主机部分用主监听地址。目标机器能连到哪个地址取决于部署，
	// 这里只给一个可直接用的绝对 URL；目标不通该地址时由 agent 按提示替换主机。
	srv.SetStageBaseURL(*addr)

	// 跨靶标知识库（knowledge.db + pocs/）与 CVE 语料（cve.db）。
	// 未配置时静默停用：这是可选的运营资产，不是运行前提。
	// 库打不开也只记一行日志继续跑 —— 一个坏掉的知识库不能把整个服务带走。
	if kbDir := config.KnowledgeDir(); kbDir != "" {
		log.Printf("[kb] 知识库目录: %s", kbDir)
		kbClient, err := kb.Open(kbDir)
		if err != nil {
			log.Printf("[kb] 知识库不可用，已禁用: %v", err)
		} else if kbClient != nil {
			defer func() { _ = kbClient.Close() }()
			srv.SetKnowledge(kbClient)
		}
		// CVE 语料缺失时静默跳过 —— 精简部署可以只带 knowledge.db 不带 cve.db。
		agent.OpenCVE(kbDir)
	} else {
		log.Printf("[kb] 未配置知识库（config.json knowledge_dir / ARTEX_KB_DIR），相关功能停用")
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("ARTEX %s backend listening on %s (data=%s, workers=%d)", version, *addr, *dataDir, mgr.Workers())
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	// Two ways out: a signal (normal stop → exit 0, the start script stops looping)
	// or a staged update / rollback (→ exit 75, the script relaunches us and the
	// bootstrap above installs the new build).
	code := 0
	select {
	case <-ctx.Done():
	case <-server.RestartRequested():
		code = selfupdate.ExitRestart
		shutdown(agent.AbortShutdown)
	}

	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	return code
}

// shutdownContext deliberately does not derive from signalCtx. If it did, the
// parent's plain context.Canceled could win the race before AbortShutdown was
// attached to the child, losing the diagnostic cause in every running Agent.
func shutdownContext(signalCtx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, shutdown := context.WithCancelCause(context.Background())
	go func() {
		select {
		case <-signalCtx.Done():
			shutdown(agent.AbortShutdown)
		case <-ctx.Done():
		}
	}()
	return ctx, shutdown
}
