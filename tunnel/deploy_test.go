// deploy_test.go 是部署辅助纯函数的单测（真实 chisel 部署属 VPS e2e 验收）。
package tunnel

import (
	"strings"
	"testing"
)

func TestRewriteURLHost(t *testing.T) {
	cases := []struct {
		name         string
		url          string
		platformAddr string
		want         string
	}{
		{"回环占位换 callback host", "http://127.0.0.1:8787/s/tok/chisel", "10.0.0.5:20001", "http://10.0.0.5:8787/s/tok/chisel"},
		{"无端口 URL", "http://example.com/s/tok/chisel", "10.0.0.5:20001", "http://10.0.0.5/s/tok/chisel"},
		{"platformAddr 非法原样返回", "http://127.0.0.1:8787/s/tok/chisel", "bad", "http://127.0.0.1:8787/s/tok/chisel"},
		{"URL 非法原样返回", "://nope", "10.0.0.5:20001", "://nope"},
	}
	for _, c := range cases {
		if got := rewriteURLHost(c.url, c.platformAddr); got != c.want {
			t.Errorf("%s: rewriteURLHost = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestVerifyTimeoutMentionsPortPublish 钉住 verify 超时的诊断措辞。
//
// 实测踩过：容器部署漏发布端口池（只映射 8787），目标侧 chisel client 拿到
// connection refused，平台侧只报「等回连超时」。错误信息里不点名「端口池要
// 发布」，下一个人会先去怀疑目标出网策略，方向整个跑偏。
func TestVerifyTimeoutMentionsPortPublish(t *testing.T) {
	msg := verifyTimeoutErr("127.0.0.1:1").Error()
	for _, want := range []string{"端口池", "20000-20100", "tunnel_probe"} {
		if !strings.Contains(msg, want) {
			t.Errorf("verify 超时错误信息缺少 %q —— 诊断会跑偏：%s", want, msg)
		}
	}
}
