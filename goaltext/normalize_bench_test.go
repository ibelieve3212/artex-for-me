package goaltext

import (
	"strings"
	"testing"
)

func BenchmarkNormalizeShortBenign(b *testing.B) {
	in := "目标 8080 端口无法访问，可能是防火墙拦截，继续探测 HTTP 服务响应头与路由结构。"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Normalize(in)
	}
}

func BenchmarkNormalizeLargePrompt16KB(b *testing.B) {
	chunk := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n{\"status\":\"ok\",\"endpoint\":\"/api/v1/users\",\"latency_ms\":14}\n"
	in := strings.Repeat(chunk, 140) + "需要验证该接口是否存在越权导出与提权风险。"
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Normalize(in)
	}
}

func BenchmarkNormalizeParallel300(b *testing.B) {
	in := strings.Repeat("扫描 443 端口并检查服务配置、TLS 证书与 API 路由。", 20) + "验证是否存在越权与 webshell 风险。"
	b.SetParallelism(300)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = Normalize(in)
		}
	})
}
