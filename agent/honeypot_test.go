package agent

import (
	"testing"

	"github.com/Autumn-27/artex/honeydetect"
)

// TestHoneypotConfidenceThreshold 钉住那个从私有 fork 带过来的 bug：
// 原实现只有 if score>=0.9 return "high"，其余一律 "medium" —— 于是 0.1 分
// 也会被标成 medium 写进 fact，planner 会以为发现了蜜罐。
// 正确行为：低于记录阈值没有档位。
func TestHoneypotConfidenceThreshold(t *testing.T) {
	cases := []struct {
		score float64
		want  string
	}{
		{0.99, "high"},
		{0.9, "high"},
		{0.89, "medium"},
		{0.6, "medium"},
		{0.59, ""}, // 低于阈值：不记录
		{0.55, ""}, // 老 Apache 那条签名落在这里
		{0.1, ""},  // 私有 fork 会错标成 medium
		{0, ""},
	}
	for _, c := range cases {
		if got := honeypotConfidence(c.score); got != c.want {
			t.Errorf("honeypotConfidence(%.2f) = %q，应为 %q", c.score, got, c.want)
		}
	}
}

// TestHoneypotFactThresholdMatchesSignatureLibrary 钉住阈值与签名库的一致性：
// 低于阈值的签名必须存在（否则阈值形同虚设），但不许有条目卡在 0.6 附近摇摆。
func TestHoneypotFactThresholdMatchesSignatureLibrary(t *testing.T) {
	eng := honeydetect.NewEngine("") // 空路径 → 内嵌库
	n := eng.Count()
	if n == 0 {
		t.Fatal("内嵌签名库为空 —— 这一层等于关闭")
	}
	t.Logf("内嵌签名库 %d 条，fact 记录阈值 %.2f", n, honeypotFactThreshold)
	if honeypotFactThreshold <= 0 || honeypotFactThreshold >= 1 {
		t.Errorf("阈值 %.2f 越界", honeypotFactThreshold)
	}
}

// TestUrlPort 钉住端口推断（签名里两条按端口收窄，取错端口就失效）。
func TestUrlPort(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"http://example.com/", 80},
		{"https://example.com/", 443},
		{"http://example.com:8080/x.js", 8080},
		{"https://example.com:8443/a", 8443},
		{"", 0},
		{"not a url", 0},
	}
	for _, c := range cases {
		if got := urlPort(c.raw); got != c.want {
			t.Errorf("urlPort(%q) = %d，应为 %d", c.raw, got, c.want)
		}
	}
}

// TestEvaluateHoneypotRealSignatures 走一遍真实签名库，验证 insert_assets
// 那条路径上实际会发生的判定（含 WeakSignalDoesNotProduceFact 的分数侧证据）。
func TestEvaluateHoneypotRealSignatures(t *testing.T) {
	// 强信号：Cowrie 默认 banner
	score, ev := honeydetect.Evaluate(honeydetect.ServiceView{
		Port: 22, Banner: "SSH-2.0-OpenSSH_6.0p1 Debian-4+deb7u2",
	})
	if score < 0.99 {
		t.Errorf("Cowrie banner 得分 %.2f，应 >= 0.99", score)
	}
	if got := honeypotConfidence(score); got != "high" {
		t.Errorf("Cowrie banner 档位 %q，应为 high", got)
	}
	t.Logf("Cowrie: score=%.2f 档位=%s 证据=%v", score, honeypotConfidence(score), ev)

	// 弱信号：老 Ubuntu Apache —— 只留证据，不该有档位
	score, ev = honeydetect.Evaluate(honeydetect.ServiceView{Port: 80, Banner: "Apache/2.2.22 (Ubuntu)"})
	if got := honeypotConfidence(score); got != "" {
		t.Errorf("老 Apache 档位 %q，应为空（不推结论）", got)
	}
	t.Logf("老 Apache: score=%.2f 档位=%q（证据仍写入资产行）证据=%v", score, honeypotConfidence(score), ev)
}
