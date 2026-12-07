package db

import (
	"net"
	"testing"
)

// 这一组测试守的是「打到别的网站去」那个事故。
//
// 上游实测数据：607 任务 auto 范围 24 条（基线只有一条，混进 play.min.io）、
// 614 是 161/4、616 是 157/1。原因不是推理出了偏差，是 AddAutoScope 根本
// 不校验归属 —— worker 在页面里看到的任何第三方主机，登记成资产就自动变成
// 测试范围，planner 下一轮照着它派活。
//
// 所以判据必须落在「哪些主机绝不该进范围」上，并且用真实出现过的主机名。

func TestIsPublicHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
		why  string
	}{
		// 事故里真实混进去的
		{"play.min.io", true, "607 任务混进的那条"},
		{"min.io", true, "根域本身"},
		{"winners.club", false, "614 混进的这条不在白名单里，靠归属关系拦"},
		// CDN / 前端库
		{"cdn.jsdelivr.net", true, ""},
		{"unpkg.com", true, ""},
		{"cdnjs.cloudflare.com", true, "更具体的后缀优先命中"},
		// 统计 / 广告
		{"www.google-analytics.com", true, ""},
		{"www.googletagmanager.com", true, ""},
		{"connect.facebook.net", true, ""},
		// 代码托管 / 文档
		{"github.com", true, ""},
		{"raw.githubusercontent.com", true, ""},
		{"docs.python.org", false, "不在表里，靠归属关系拦"},
		// 对象存储
		{"bucket.s3.amazonaws.com", true, ""},
		{"oss-cn-hangzhou.aliyuncs.com", true, ""},
		// 目标自己的域名（绝不能被当成公共设施）
		{"example.com", false, ""},
		{"api.example.com", false, ""},
		{"cc.v6x8.com", false, ""},
		{"notmin.io", false, "后缀必须按点边界匹配，不能字符串包含"},
		{"min.io.evil.com", false, "伪装成 min.io 子串的目标域名"},
		{"", false, "空串"},
	}
	for _, c := range cases {
		if got := isPublicHost(c.host); got != c.want {
			t.Errorf("isPublicHost(%q) = %v, 期望 %v %s", c.host, got, c.want, c.why)
		}
	}
}

// TestScopeBasesBelongs 是归属判定的核心：三种成立方式，以及不该成立的。
func TestScopeBasesBelongs(t *testing.T) {
	bases := []TaskScope{
		{Kind: "root_domain", Domain: "v6x8.com", Source: "agent"},
		{Kind: "ip", Net: "10.0.188.0/24", Source: "manual"},
		{Kind: "subdomain", Domain: "api.example.org", Source: "agent"},
	}
	sb := loadScopeBases(bases)

	cases := []struct {
		domain string
		ip     string
		want   bool
		why    string
	}{
		{"v6x8.com", "", true, "根域本身"},
		{"admin.v6x8.com", "", true, "同根域的子域"},
		{"a.b.v6x8.com", "", true, "多级子域"},
		{"10.0.188.136", "", true, "落在基线网段里的域名栏（其实是 IP）"},
		{"", "10.0.188.136", true, "ip 栏命中网段"},
		{"", "10.0.188.255", true, "网段边界"},
		{"", "10.0.189.1", false, "隔壁网段"},
		{"api.example.org", "", true, "基线里点名的子域"},
		{"other.example.org", "", true, "同根域（example.org）也算横向"},
		{"v6x8.com.evil.net", "", false, "把目标域名当子域的前缀攻击"},
		{"evil.net", "", false, "完全无关的域"},
		{"", "", false, "两样都没有"},
	}
	for _, c := range cases {
		if got := sb.belongs(c.domain, c.ip); got != c.want {
			t.Errorf("belongs(%q,%q) = %v, 期望 %v %s", c.domain, c.ip, got, c.want, c.why)
		}
	}
}

// TestScopeBasesEmptyRejectsEverything 钉住 fail-closed：没有基线时，
// 任何自动入范围都不放行。这是修正后的行为 —— 以前「没有基线」= 无条件放行，
// 正是 607/614/616 那三个任务的形态。
func TestScopeBasesEmptyRejectsEverything(t *testing.T) {
	sb := loadScopeBases(nil)
	for _, h := range []string{"v6x8.com", "admin.v6x8.com", "10.0.188.136"} {
		if sb.belongs(h, h) {
			t.Errorf("空基线却放行了 %q —— 这正是污染复现的路径", h)
		}
	}
}

func TestParseScopeCIDR(t *testing.T) {
	cases := []struct {
		in  string
		ok  bool
		net string
		why string
	}{
		{"10.0.188.0/24", true, "10.0.188.0/24", "标准网段"},
		{"10.0.188.136", true, "10.0.188.136/32", "裸 IPv4 补 /32"},
		{"2001:db8::1", true, "2001:db8::1/128", "裸 IPv6 补 /128"},
		{"", false, "", "空串"},
		{"not-a-cidr", false, "", "垃圾输入"},
		{" 10.0.0.0/8 ", true, "10.0.0.0/8", "两侧空白"},
	}
	for _, c := range cases {
		n := parseScopeCIDR(c.in)
		if c.ok != (n != nil) {
			t.Errorf("parseScopeCIDR(%q) 是否解析成功不符（期望 %v）", c.in, c.ok)
			continue
		}
		if n != nil && n.String() != c.net {
			t.Errorf("parseScopeCIDR(%q) = %q, 期望 %q %s", c.in, n.String(), c.net, c.why)
		}
	}
	// 单独验一次「网段真的能判包含」，避免只比字符串
	n := parseScopeCIDR("10.0.188.0/24")
	if !n.Contains(net.ParseIP("10.0.188.7")) {
		t.Error("/24 网段没能包含其内的地址")
	}
	if n.Contains(net.ParseIP("10.0.189.7")) {
		t.Error("/24 网段错误地包含了网段外的地址")
	}
}

// TestLoadScopeBasesIgnoresNonAddressKinds 钉住：company / icp / keyword
// 这些无法用域名比对的 kind 不会凭空产生「放行一切」的判据。
func TestLoadScopeBasesIgnoresNonAddressKinds(t *testing.T) {
	sb := loadScopeBases([]TaskScope{
		{Kind: "company", Value: "某公司", Source: "manual"},
		{Kind: "keyword", Value: "后台", Source: "manual"},
		{Kind: "icp", Value: "京ICP备00000000号", Source: "manual"},
	})
	if len(sb.roots) != 0 || len(sb.hosts) != 0 || len(sb.nets) != 0 {
		t.Fatalf("非地址类 kind 产生了判据: roots=%v hosts=%v nets=%d", sb.roots, sb.hosts, len(sb.nets))
	}
	if sb.belongs("anything.com", "1.2.3.4") {
		t.Error("只有 company/keyword/icp 基线时不该放行任何主机")
	}
}

// TestScopeBelongsToBaseKinds 是 planner 调 add_task_scope 时的闸：
// 同根域放行，跨根域走审批。
func TestScopeBelongsToBaseKinds(t *testing.T) {
	bases := []TaskScope{{Kind: "root_domain", Domain: "v6x8.com", Source: "agent"}}
	sb := loadScopeBases(bases)

	if !sb.belongs("ad.v6x8.com", "") {
		t.Error("同根域应属于基线")
	}
	if sb.belongs("winners.club", "") {
		t.Error("跨根域不该属于基线")
	}
	if !sb.belongs("", "10.0.188.1") == false {
		// 没有 ip 基线时不该放行任何 IP
		t.Error("没有 ip 基线却放行了 IP")
	}
}

// TestNetContainsNet 钉住超级网段那道口子。
//
// 事故形态：基线 10.0.188.0/24，planner 申请 10.0.188.0/16 —— 首地址
// 10.0.188.0 落在基线里，只看首地址就放行了，实际范围从 256 个地址变成
// 65536 个，放宽 256 倍且完全静默。
func TestNetContainsNet(t *testing.T) {
	base := parseScopeCIDR("10.0.188.0/24")
	cases := []struct {
		in   string
		want bool
		why  string
	}{
		{"10.0.188.0/24", true, "同一个网段"},
		{"10.0.188.5/32", true, "单个地址在段内"},
		{"10.0.188.128/25", true, "更窄的子段"},
		{"10.0.188.0/16", false, "超级网段：首地址在段内但跨度大 256 倍"},
		{"10.0.0.0/8", false, "更大的超级网段"},
		{"10.0.189.0/24", false, "隔壁网段"},
		{"10.0.0.0/16", false, "完全不重叠"},
		{"2001:db8::/32", false, "IPv6 不能与 IPv4 网段比"},
	}
	for _, c := range cases {
		inner := parseScopeCIDR(c.in)
		if got := netContainsNet(base, inner); got != c.want {
			t.Errorf("netContainsNet(10.0.188.0/24, %s) = %v, 期望 %v %s", c.in, got, c.want, c.why)
		}
	}
	if netContainsNet(base, nil) {
		t.Error("nil 网段不该被判为被包含")
	}
}

// TestLastIPOf 是 netContainsNet 的底座，单独验一次边界。
func TestLastIPOf(t *testing.T) {
	cases := []struct{ net, want string }{
		{"10.0.188.0/24", "10.0.188.255"},
		{"10.0.0.0/8", "10.255.255.255"},
		{"192.168.1.7/32", "192.168.1.7"},
	}
	for _, c := range cases {
		got := lastIPOf(parseScopeCIDR(c.net)).String()
		if got != c.want {
			t.Errorf("lastIPOf(%s) = %s, 期望 %s", c.net, got, c.want)
		}
	}
}
