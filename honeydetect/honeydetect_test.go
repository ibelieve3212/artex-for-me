package honeydetect

import (
	"os"
	"path/filepath"
	"testing"
)

// 这一组测试守三件事：
//  1. 真蜜罐特征能命中（否则这层等于没做）
//  2. 空条件签名永不命中、真实老系统不被高分误伤（否则会把真实目标降级）
//  3. 签名文件缺失/损坏时回落内嵌库，永不空载

func TestEvaluateHitsRealHoneypots(t *testing.T) {
	cases := []struct {
		name string
		view ServiceView
		want string // 期望出现在证据里的签名名
		min  float64
	}{
		{
			name: "Cowrie 默认 SSH banner",
			view: ServiceView{Port: 22, Banner: "SSH-2.0-OpenSSH_6.0p1 Debian-4+deb7u2"},
			want: "cowrie_default_ssh_banner", min: 0.99,
		},
		{
			name: "Kippo twisted 协议指纹",
			view: ServiceView{Port: 22, Banner: "bad packet length 1234"},
			want: "kippo_twisted_bad_packet_length", min: 0.85,
		},
		{
			name: "Glastopf 默认页面",
			view: ServiceView{Port: 80, Title: "Home", Body: "<h2>My Resource/</h2>"},
			want: "glastopf_default_page", min: 0.9,
		},
		{
			name: "Dionaea 默认证书 issuer",
			view: ServiceView{Port: 443, CertIssuer: "C=DE, O=dionaea.carnivore.it, CN=Nepenthes Development Team"},
			want: "dionaea_default_cert_issuer", min: 0.9,
		},
		{
			name: "HFish 登录页 x.js（8080 端口才命中）",
			view: ServiceView{Port: 8080, Body: `<script src="/x.js"></script>`},
			want: "hfish_default_web_xjs", min: 0.7,
		},
	}
	eng := NewEngine(filepath.Join(t.TempDir(), "missing.json")) // 走内嵌库
	for _, c := range cases {
		score, evidence := eng.Evaluate(c.view)
		found := false
		for _, e := range evidence {
			if len(e) >= len(c.want) && e[:len(c.want)] == c.want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: 没命中 %s，实际 score=%.2f evidence=%v", c.name, c.want, score, evidence)
			continue
		}
		if score < c.min {
			t.Errorf("%s: score=%.2f 低于预期 %.2f", c.name, score, c.min)
		}
	}
}

// TestHFishRequiresPort 钉住「宽泛子串必须靠端口收窄」：
// x.js 在 80 端口不该命中，否则任何引用 x.js 的站点都会被标成蜜罐。
func TestHFishRequiresPort(t *testing.T) {
	eng := NewEngine(filepath.Join(t.TempDir(), "missing.json"))
	score, evidence := eng.Evaluate(ServiceView{Port: 80, Body: `<script src="/x.js"></script>`})
	if score > 0 {
		t.Errorf("80 端口上的 x.js 不该命中 HFish 签名，实际 score=%.2f evidence=%v", score, evidence)
	}
}

// TestRealServerNotFlagged 钉住误伤：一台真实的旧 Ubuntu Apache 不该被高分标成蜜罐。
func TestRealServerNotFlagged(t *testing.T) {
	eng := NewEngine(filepath.Join(t.TempDir(), "missing.json"))
	score, evidence := eng.Evaluate(ServiceView{
		Port:   80,
		Banner: "Apache/2.2.22 (Ubuntu)",
		Title:  "It works!",
		Body:   "<h1>It works!</h1>",
	})
	if score >= 0.6 {
		t.Errorf("真实老 Apache 被标到 %.2f，会触发降级交互（证据 %v）", score, evidence)
	}
	t.Logf("老 Apache 得分 %.2f（低于 0.6 记录阈值，只留证据不推结论）", score)
}

func TestEmptyRuleNeverMatches(t *testing.T) {
	var m MatchRule
	if !m.empty() {
		t.Fatal("空 MatchRule 的 empty() 应为 true")
	}
	if m.matches(ServiceView{Port: 22, Banner: "anything", Title: "anything"}) {
		t.Error("空条件签名匹配了一切 —— 这是最危险的一类 bug")
	}
	eng := NewEngine(filepath.Join(t.TempDir(), "missing.json"))
	for _, s := range eng.signatures() {
		if s.Match.empty() {
			t.Errorf("签名 %s 没有任何条件，会匹配一切", s.Name)
		}
		if s.Name == "" || s.Product == "" || s.Source == "" {
			t.Errorf("签名 %+v 缺 name/product/source —— 没有出处的签名不许收录", s)
		}
		if s.Confidence <= 0 || s.Confidence > 1 {
			t.Errorf("签名 %s 置信度 %.2f 越界", s.Name, s.Confidence)
		}
	}
}

// TestMissingSignatureFileFallsBackToEmbedded 钉住「永不空载」：
// 签名文件不存在时用内嵌库，签名条数不为 0。
func TestMissingSignatureFileFallsBackToEmbedded(t *testing.T) {
	eng := NewEngine(filepath.Join(t.TempDir(), "nope", "honeypot.json"))
	if n := eng.Count(); n == 0 {
		t.Fatal("签名文件缺失时内嵌库没生效 —— 这层等于关闭")
	} else {
		t.Logf("签名文件缺失，回落内嵌库 %d 条", n)
	}
}

// TestCorruptSignatureFileFallsBack 钉住：签名文件写坏了也不许让这一层失效。
func TestCorruptSignatureFileFallsBack(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "honeypot.json")
	if err := os.WriteFile(p, []byte("{ this is not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(p)
	if n := eng.Count(); n == 0 {
		t.Fatal("签名文件损坏时没有回落内嵌库")
	}
}

// TestHotReloadByMtime 钉住热更新：改文件即生效，不用重启。
func TestHotReloadByMtime(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "honeypot.json")
	write := func(body string) {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"signatures":[{"name":"first","product":"P","confidence":0.9,"source":"t","match":{"banner_substr":"ALPHA"}}]}`)
	eng := NewEngine(p)
	if s, _ := eng.Evaluate(ServiceView{Banner: "ALPHA"}); s == 0 {
		t.Fatal("首次加载的 ALPHA 签名没命中")
	}
	if s, _ := eng.Evaluate(ServiceView{Banner: "BETA"}); s != 0 {
		t.Fatal("BETA 不该命中")
	}

	// 换签名库：BETA 命中、ALPHA 失效
	write(`{"signatures":[{"name":"second","product":"P","confidence":0.8,"source":"t","match":{"banner_substr":"BETA"}}]}`)
	// 显式推进 mtime，避免文件系统时间精度导致 mtime 不变
	bumpMtime(t, p)
	if s, _ := eng.Evaluate(ServiceView{Banner: "BETA"}); s == 0 {
		t.Error("改文件后 BETA 没命中 —— 热更新没生效")
	}
	if s, _ := eng.Evaluate(ServiceView{Banner: "ALPHA"}); s != 0 {
		t.Error("改文件后旧签名 ALPHA 还命中 —— 缓存没失效")
	}
}

func TestContainsFoldRequiresObservation(t *testing.T) {
	if containsFold("", "SSH") {
		t.Error("没有观察值（空 haystack）不该算命中")
	}
	if !containsFold("ssh-2.0-openSSH_6.0", "openssh") {
		t.Error("大小写不敏感匹配失败")
	}
}
