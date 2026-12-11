package main

// Opt-in pprof 调试端口。
//
// 为什么需要：4 核机器上问「CPU 花在哪」，ps / docker stats 只能回答「哪个进程」，
// 回答不了「Go 里哪段代码」。这个端口让 `go tool pprof` 直接拿到火焰图。
//
// 默认关闭，且只绑本机回环：pprof 没有任何鉴权，暴露出去等于把进程内存和
// goroutine 栈送给任何人。要用时显式开：
//
//   ARTEX_PPROF=1  [ARTEX_PPROF_ADDR=127.0.0.1:6060]
//
//   go tool pprof -http=:8081 http://<host>:6060/debug/pprof/profile?seconds=30
//   curl -s http://127.0.0.1:6060/debug/pprof/goroutine?debug=1 | head -40
//
// 注意 server 包用的是自己的 ServeMux（server.go:767），所以 DefaultServeMux
// 上的这些路由不会混进业务端口 :8787。

import (
	"log"
	"net/http"
	_ "net/http/pprof" // 注册 /debug/pprof/* 到 DefaultServeMux
	"os"
	"strings"
)

// startPprof 在 ARTEX_PPROF 非空且不为 "0" 时启动调试监听。
func startPprof() {
	v := strings.TrimSpace(os.Getenv("ARTEX_PPROF"))
	if v == "" || v == "0" {
		return
	}
	addr := strings.TrimSpace(os.Getenv("ARTEX_PPROF_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:6060"
	}
	go func() {
		log.Printf("[pprof] 调试端口已开启：http://%s/debug/pprof/（无鉴权，勿对外暴露）", addr)
		if err := http.ListenAndServe(addr, nil); err != nil {
			log.Printf("[pprof] 启动失败: %v", err)
		}
	}()
}
