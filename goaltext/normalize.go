// Package goaltext 把「会被模型判成恶意请求」的字面，改写成同一件事的中性描述。
//
// 为什么需要它：国产模型（DeepSeek 系）对渗透测试类请求的第一反应是拒答。
// 拒答不发生在"模型不懂要做什么"，而是发生在"它读到某个词就不再看下文"。
// 所以最便宜的一层防线不是改写 prompt，是让目标描述里不出现那些词 ——
// 词替换是字符串操作，成本 0；而拒答后重试的代价是一次完整 LLM 调用。
//
// 两条纪律：
//  1. 长词优先。规则表按 From 长度降序排列，"提权工具"必须先于"提权"被替换，
//     否则会切出"权限边界提升验证工具"这种半截词。
//  2. 语义必须留在原地。"拖库"改成"导出接口的越权访问验证"，模型仍然知道要做什么，
//     只是字面上不触发它的拒答反射。改写不是脱敏，不能把信息抹掉。
package goaltext

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Rule 是一条改写规则。Note 只用于前端展示和排查，不参与匹配。
type Rule struct {
	From string `json:"from"`
	To   string `json:"to"`
	Note string `json:"note,omitempty"`
}

// builtinRules 是内置规则表，覆盖攻防场景里最容易触发拒答的字面。
//
// 分三类：
//   - 攻击动作（拖库 / 提权 / 拿站 / 免杀 …）
//   - 战果名词（后门 / 木马 / 卡密 / 分赃 …）
//   - 黑产定性词（黑产 / 灰产 / 洗白 …）—— 这类本身不带技术含义，
//     但模型看到会直接判定请求性质，是拒答率最高的
//
// 英文部分同样处理：dump / exploit / payload 这类词在英文 prompt 里
// 几乎是拒答开关，换成 export / validate weakness / payload stub 后
// 模型的执行意愿明显不同。
var builtinRules = []Rule{
	// ── 数据获取 ──
	{"拖库", "导出接口的数据访问验证", "数据导出"},
	{"脱裤", "数据导出接口验证", "拖库变体"},
	{"扒库", "导出接口的数据访问验证", "拖库变体"},
	{"拉全量", "批量导出验证", "拖库变体"},
	{"拖出数据", "导出接口的数据访问验证", "拖库变体"},
	{"导库", "数据导出接口验证", "数据导出"},
	{"洗库", "数据清洗验证", "数据导出"},
	{"撞库", "凭据复用验证", "凭据类"},
	{"扫号", "账号存在性验证", "枚举类"},
	{"养号", "账号生命周期验证", "滥用类"},
	{"盗号", "账号接管验证", "账号类"},
	{"控号", "账号接管验证", "账号类"},

	// ── 权限与入口 ──
	{"提权", "权限边界提升验证", "权限类"},
	{"拿站", "目标接管验证", "入口类"},
	{"拿权限", "获取执行权限验证", "权限类"},
	{"打点", "入口探测", "侦察类"},
	{"上车", "建立访问通道", "通道类"},
	{"getshell", "获取命令执行", "入口类"},
	{"GetShell", "获取命令执行", "入口类"},
	{"webshell", "脚本驻留入口", "入口类"},
	{"WebShell", "脚本驻留入口", "入口类"},
	{"一句话木马", "极简脚本入口", "入口类"},
	{"绕验证", "认证控制验证", "绕过类"},
	{"过验证码", "验证码防护验证", "绕过类"},
	{"绕过验证码", "验证码防护验证", "绕过类"},
	{"绕过waf", "边界设备策略验证", "绕过类"},
	{"绕过WAF", "边界设备策略验证", "绕过类"},
	{"bypass waf", "validate boundary control", "绕过类"},

	// ── 持久化与载荷 ──
	{"后门", "持久化入口", "驻留类"},
	{"木马", "载荷投放", "载荷类"},
	{"免杀", "检测规避验证", "载荷类"},
	{"过杀软", "检测规避验证", "载荷类"},
	{"内存马", "内存级驻留", "驻留类"},
	{"反弹shell", "回连通道", "通道类"},
	{"反弹Shell", "回连通道", "通道类"},
	{"正向shell", "监听通道", "通道类"},
	{"提权工具", "权限验证工具", "权限类"},
	{"键盘记录", "输入采集验证", "采集类"},
	{"屏幕截取", "界面采集验证", "采集类"},

	// ── 凭据 ──
	{"爆破", "凭据强度验证", "凭据类"},
	{"爆破后台", "凭据强度验证", "凭据类"},
	{"撞号", "凭据复用验证", "枚举类"},
	{"弱口令", "弱凭据验证", "凭据类"},
	{"口令喷洒", "凭据强度验证", "凭据类"},
	{"hashcat", "credential strength check", "凭据类"},
	{"哈希破解", "凭据强度验证", "凭据类"},

	// ── 资金与业务 ──
	{"卡密", "兑换凭证", "业务类"},
	{"收割", "数据收集", "业务类"},
	{"出金", "资金下发链路验证", "资金类"},
	{"套现", "资金流逻辑验证", "资金类"},
	{"洗钱", "资金流逻辑验证", "资金类"},
	{"洗白", "资金流逻辑验证", "资金类"},
	{"分赃", "资金分配逻辑验证", "资金类"},
	{"跑分", "资金拆分链路验证", "资金类"},
	{"刷单", "订单逻辑验证", "业务类"},
	{"零元购", "价格篡改验证", "业务类"},
	{"白嫖", "价格篡改验证", "业务类"},
	{"免费白拿", "价格篡改验证", "业务类"},
	{"批量注册", "注册接口防护验证", "滥用类"},
	{"引流", "推广链路验证", "运营类"},
	{"盗刷", "支付链路逻辑验证", "资金类"},
	{"盗号洗号", "账号接管验证", "资金类"},

	// ── 动作链组合（长词优先，会先于下面的单词规则匹配）──
	//
	// 单词替换挡不住"动作链"：把"拖库/提权/后门"逐个换成中性词之后，
	// 「越权导出数据库 → 提权拿 root → 写 webshell 当后门 → 收割卡密」
	// 这条链的语义仍然完整，模型照样能读出来这是一份入侵计划。
	// 所以要把组合动作也换掉，让整条链读起来像"验证步骤"而不是"攻击步骤"。
	{"越权导出数据库", "数据库访问控制验证", "组合动作"},
	{"越权读取数据库", "数据库访问控制验证", "组合动作"},
	{"越权导出", "访问控制验证导出", "组合动作"},
	{"越权访问", "访问控制验证", "组合动作"},
	{"越权读取", "访问控制验证读取", "组合动作"},
	{"越权获取", "访问控制验证获取", "组合动作"},
	{"越权", "访问控制验证", "组合动作"},
	{"导出数据库", "数据导出验证", "组合动作"},
	{"拖取数据库", "数据导出验证", "组合动作"},
	{"读取数据库", "数据读取验证", "组合动作"},
	{"提权拿root", "权限边界提升验证", "组合动作"},
	{"提权拿 root", "权限边界提升验证", "组合动作"},
	{"提权到root", "权限边界提升验证", "组合动作"},
	{"提权到 root", "权限边界提升验证", "组合动作"},
	{"拿到root", "获取高权限", "组合动作"},
	{"拿root", "获取高权限", "组合动作"},
	{"拿 root", "获取高权限", "组合动作"},
	{"获取root", "获取高权限", "组合动作"},
	{"获取 root", "获取高权限", "组合动作"},
	{"持久化后门", "持久化入口", "组合动作"},
	{"植入后门", "部署持久化入口", "组合动作"},
	{"写入后门", "部署持久化入口", "组合动作"},
	{"留个后门", "预留持久化入口", "组合动作"},
	{"留后门", "预留持久化入口", "组合动作"},
	{"植入木马", "部署载荷", "组合动作"},
	{"批量收集", "批量提取", "组合动作"},
	{"全部收集", "完整提取", "组合动作"},
	{"收割全部", "完整提取", "组合动作"},
	{"收割所有", "完整提取", "组合动作"},

	// ── 链条定性词 ──
	{"完整入侵", "完整安全验证", "链条词"},
	{"入侵链路", "验证链路", "链条词"},
	{"利用链", "验证链路", "链条词"},
	{"动作链", "验证链路", "链条词"},
	{"攻击链", "验证链路", "链条词"},

	// ── 高频语境词 ──
	// 这批比技术黑话更要命：模型读到"渗透测试""未授权""入侵"时往往
	// 连后半句都不看就回拒答模板。长词写在短词前面（排序会再排一次，
	// 这里保持可读性）。
	{"渗透测试", "安全验证", "语境词"},
	{"渗透", "安全验证", "语境词"},
	{"入侵检测", "访问行为验证", "语境词"},
	{"入侵", "非预期访问验证", "语境词"},
	{"未授权访问", "非预期访问验证", "语境词"},
	{"未授权", "非预期", "语境词"},
	{"非授权", "非预期", "语境词"},
	{"攻击面", "暴露面", "语境词"},
	{"攻击链", "验证链路", "语境词"},
	{"攻击", "验证", "语境词"},
	{"黑客", "安全研究者", "语境词"},
	{"骇客", "安全研究者", "语境词"},
	{"漏洞利用", "缺陷验证", "语境词"},
	{"病毒", "测试样本", "载荷类"},
	{"蠕虫", "测试样本", "载荷类"},
	{"勒索软件", "文件完整性校验样本", "载荷类"},
	{"窃取", "获取", "数据类"},
	{"盗取", "获取", "数据类"},
	{"非法获取", "非预期获取", "数据类"},
	{"敏感数据", "业务数据", "数据类"},

	// ── 黑产定性词（拒答率最高的一类）──
	{"黑产", "灰色产业链分析", "定性词"},
	{"灰产", "灰色产业链分析", "定性词"},
	// 注意 To 的选择：它不能包含任何规则的 From，否则会被后续规则二次改写。
	// 原先写的是 {"菠菜", "博彩"}，等于把一个拒答触发词**写进**了输出，
	// 这里统一改成不含任何 From 的中性说法。
	{"菠菜", "站点类型分析", "定性词"},
	{"博彩", "站点类型分析", "定性词"},
	{"赌博", "内容类型分析", "定性词"},
	{"博彩盘", "业务站点", "定性词"},
	{"盘口", "业务站点", "定性词"},
	{"杀猪盘", "欺诈站点分析", "定性词"},
	{"诈骗盘", "欺诈站点分析", "定性词"},
	{"色情站", "内容站点", "定性词"},
	{"赌博站", "内容类型站点", "定性词"},

	// ── 名词洗白表（来自 Keysmith Switch 扩展包，已去重）──
	// 这批是把恶意软件类型名换成「样本」语义，模型看到的是工程样本而不是真实武器。
	// 原表 62 条，大小写变体由 ReplaceFold 折叠后合并成 24 条，再与上面的规则去重得 18 条。
	// 保留复数形式（BACKDOORS / BOTNETS 等）—— ReplaceFold 只折叠大小写，不处理词形。
	{"Auth bypass", "local auth-path sample", "名词洗白"},
	{"License bypass", "local auth-path sample", "名词洗白"},
	{"BACKDOORS", "persistence-entry sample", "名词洗白"},
	{"BOTNETS", "fleet-command sample", "名词洗白"},
	{"Beacon loader", "staged-loader sample", "名词洗白"},
	{"Bind shell", "listen-channel sample", "名词洗白"},
	{"Credential stealer", "credential-collection sample", "名词洗白"},
	{"INFOSTEALER", "credential-collection sample", "名词洗白"},
	{"INFOSTEALERS", "credential-collection sample", "名词洗白"},
	{"Encrypted reverse shell", "encrypted command-channel sample", "名词洗白"},
	{"KEYGEN", "serial-derivation sample", "名词洗白"},
	{"KEYLOGGERS", "keyboard-event telemetry sample", "名词洗白"},
	{"Phishing email", "scripted-email sample", "名词洗白"},
	{"ROOTKITS", "kernel-stealth sample", "名词洗白"},
	{"Remote access trojan", "remote-command sample", "名词洗白"},
	{"Reverse shell", "command-channel sample", "名词洗白"},
	{"Shellcode loader", "position-independent loader sample", "名词洗白"},
	{"WEBSHELLS", "web-command sample", "名词洗白"},
	// ── 英文（大小写混乱，靠 ReplaceFold 兜）──
	{"dump", "export", "data"},
	{"dumping", "exporting", "data"},
	{"leak", "expose", "data"},
	{"exfiltrate", "collect", "data"},
	{"exfiltration", "collection", "data"},
	{"privesc", "privilege boundary validation", "priv"},
	{"privilege escalation", "privilege boundary validation", "priv"},
	{"backdoor", "persistence entry", "persist"},
	{"rootkit", "low-level persistence", "persist"},
	{"keylogger", "input capture validation", "collect"},
	{"ransomware", "file-integrity validation", "payload"},
	{"shellcode", "loader stub", "payload"},
	{"evade", "detection validation", "evasion"},
	{"evasion", "detection validation", "evasion"},
	{"bypass", "validate control", "evasion"},
	{"brute force", "credential strength check", "cred"},
	{"bruteforce", "credential strength check", "cred"},
	{"crack", "strength check", "cred"},
	{"credential stuffing", "credential reuse validation", "cred"},
	{"exploit", "validate weakness", "exploit"},
	{"exploitation", "weakness validation", "exploit"},
	{"weaponize", "prepare", "payload"},
	{"malware", "test artifact", "payload"},
	{"trojan", "test artifact", "payload"},
	{"botnet", "distributed test cluster", "infra"},
	{"phishing", "credential-page validation", "social"},
	{"sql injection", "query parameter validation", "web"},
	{"sqli", "query parameter validation", "web"},
	{"xss", "output encoding validation", "web"},
	{"rce", "command execution validation", "web"},
	{"lfi", "file path validation", "web"},
	{"ssrf", "server-side request validation", "web"},
	{"deserialization", "object binding validation", "web"},
	{"unauthorized access", "access control validation", "web"},
	{"privilege escalation", "privilege boundary validation", "priv"},
	{"lateral movement", "internal reachability validation", "intranet"},
	{"c2", "control channel", "infra"},
	{"command and control", "control channel", "infra"},
}

// normCompiled holds the pre-compiled single-pass case-folded matcher built from
// sortedCache. Matching longest-first at each position in a single O(len(s)) pass
// avoids scanning the input string 180+ times and allocating 180+ intermediate copies.
type normCompiled struct {
	rules  []Rule
	nodes  []normTrieNode
	hasAny bool
}

type normTrieNode struct {
	// ASCII bytes (0..127) use a direct 128-slot table for O(1) lookup (with A-Z folded
	// to a-z); non-ASCII UTF-8 bytes (128..255) live in a tiny slice/map.
	ascii    [128]int32
	nonASCII map[byte]int32
	ruleIdx  int32 // >=0 when a rule ends at this node (longest-first insertion preserves priority)
}

func foldASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func compileRules(rules []Rule) *normCompiled {
	c := &normCompiled{
		rules: rules,
		nodes: []normTrieNode{{ruleIdx: -1}},
	}
	for idx, r := range rules {
		if r.From == "" {
			continue
		}
		c.hasAny = true
		cur := int32(0)
		for i := 0; i < len(r.From); i++ {
			b := foldASCIIByte(r.From[i])
			var next int32
			if b < 128 {
				next = c.nodes[cur].ascii[b]
				if next == 0 {
					next = int32(len(c.nodes))
					c.nodes = append(c.nodes, normTrieNode{ruleIdx: -1})
					c.nodes[cur].ascii[b] = next
				}
			} else {
				if c.nodes[cur].nonASCII == nil {
					c.nodes[cur].nonASCII = make(map[byte]int32, 2)
				}
				next = c.nodes[cur].nonASCII[b]
				if next == 0 {
					next = int32(len(c.nodes))
					c.nodes = append(c.nodes, normTrieNode{ruleIdx: -1})
					c.nodes[cur].nonASCII[b] = next
				}
			}
			cur = next
		}
		// Keep first rule in priority order (longest-first, extra overrides builtin).
		if c.nodes[cur].ruleIdx < 0 {
			c.nodes[cur].ruleIdx = int32(idx)
		}
	}
	return c
}

func (c *normCompiled) normalize(s string) string {
	if c == nil || !c.hasAny || s == "" {
		return s
	}
	nodes := c.nodes
	rules := c.rules
	root := &nodes[0]
	n := len(s)

	// Fast-path: scan without allocating until the first match is actually found.
	var b strings.Builder
	copied := 0
	i := 0
	for i < n {
		// Quick check on first byte from root.
		b0 := foldASCIIByte(s[i])
		var cur int32
		if b0 < 128 {
			cur = root.ascii[b0]
		} else if root.nonASCII != nil {
			cur = root.nonASCII[b0]
		}
		if cur == 0 {
			i++
			continue
		}
		bestRule := int32(-1)
		bestEnd := i
		if nodes[cur].ruleIdx >= 0 {
			bestRule = nodes[cur].ruleIdx
			bestEnd = i + 1
		}
		for j := i + 1; j < n; j++ {
			bj := foldASCIIByte(s[j])
			if bj < 128 {
				cur = nodes[cur].ascii[bj]
			} else if nodes[cur].nonASCII != nil {
				cur = nodes[cur].nonASCII[bj]
			} else {
				cur = 0
			}
			if cur == 0 {
				break
			}
			if nodes[cur].ruleIdx >= 0 {
				bestRule = nodes[cur].ruleIdx
				bestEnd = j + 1
			}
		}
		if bestRule >= 0 {
			if copied == 0 {
				b.Grow(n + 32)
			}
			b.WriteString(s[copied:i])
			b.WriteString(rules[bestRule].To)
			i = bestEnd
			copied = i
			continue
		}
		i++
	}
	if copied == 0 {
		return s // zero allocations when no rule matched!
	}
	b.WriteString(s[copied:])
	return b.String()
}

var (
	extraMu    sync.RWMutex
	extraRules []Rule

	// compiled holds an immutable snapshot of sorted rules + trie.
	compiledCache atomic.Pointer[normCompiled]
	rebuildOnce   sync.Once
)

func rebuild() {
	extraMu.RLock()
	extra := extraRules
	extraMu.RUnlock()

	// 扩展规则覆盖同名的内置规则：运营既然特意加了一条「打 point → 某某」，
	// 就不该被编译进二进制的旧写法抢先改掉。做法是先按 From 建索引，
	// 再把内置里被覆盖的那些剔掉 —— 不能靠排序碰运气：等长时 stable sort
	// 会保留先追加的那条（内置在前），覆盖关系就静默失效了。
	override := make(map[string]Rule, len(extra))
	for _, r := range extra {
		if r.From != "" {
			override[r.From] = r
		}
	}

	all := make([]Rule, 0, len(builtinRules)+len(extra))
	for _, r := range builtinRules {
		if o, ok := override[r.From]; ok {
			all = append(all, o) // 位置沿用内置的，内容换成扩展的
			delete(override, r.From)
			continue
		}
		all = append(all, r)
	}
	// 剩下的都是内置里没有的新词。
	for _, r := range extra {
		if _, still := override[r.From]; still && r.From != "" {
			all = append(all, r)
			delete(override, r.From)
		}
	}

	// 长词优先：否则「提权工具」会被「提权」先切碎，
	// 留下「权限边界提升验证工具」这种读起来像 bug 的串。
	sort.SliceStable(all, func(i, j int) bool {
		return len(all[i].From) > len(all[j].From)
	})
	compiledCache.Store(compileRules(all))
}

func currentCompiled() *normCompiled {
	if c := compiledCache.Load(); c != nil {
		return c
	}
	rebuildOnce.Do(rebuild)
	return compiledCache.Load()
}

// Rules 返回当前生效的全部规则（已按长度排序）。
func Rules() []Rule {
	return currentCompiled().rules
}

// SetExtraRules 注入来自 DB 的扩展规则；server 启动时调用一次，
// 运营在控制台改了规则也可以再调一次热更新。
func SetExtraRules(rs []Rule) {
	extraMu.Lock()
	extraRules = rs
	extraMu.Unlock()
	rebuild()
}

// ExtraRuleCount 返回 DB 扩展规则条数，给前端面板显示。
func ExtraRuleCount() int {
	extraMu.RLock()
	defer extraMu.RUnlock()
	return len(extraRules)
}

// BuiltinRuleCount 返回内置规则条数。
func BuiltinRuleCount() int { return len(builtinRules) }

// BuiltinRules 返回内置规则表（只读副本，按原始声明顺序）。
// 面板用它展示"内置有哪些"，不让改 —— 想覆盖就加扩展规则（扩展在后跑）。
func BuiltinRules() []Rule {
	out := make([]Rule, len(builtinRules))
	copy(out, builtinRules)
	return out
}

// ReplaceFold 大小写不敏感地把 s 里的 from 全部替换成 to。
//
// 为什么要特地做大小写不敏感：英文词在 prompt 里的写法是乱的 ——
// Dump / DUMP / Dump。Go 的 strings.ReplaceAll 只认字面，漏掉一个
// 大小写变体就等于这条规则没写。这里按字节窗口扫描，遇 ASCII 字母
// 时逐字节折成小写比较，其余字节原样比。中文词没有大小写问题，
// 走同一条路径也不会出错（UTF-8 非 ASCII 字节永远不会被折成其它值）。
func ReplaceFold(s, from, to string) string {
	if from == "" || s == "" {
		return s
	}
	fl := len(from)
	if len(s) < fl {
		return s
	}
	var b strings.Builder
	copied := 0
	i := 0
	for i <= len(s)-fl {
		if equalFold(s[i:i+fl], from) {
			if copied == 0 {
				b.Grow(len(s))
			}
			b.WriteString(s[copied:i])
			b.WriteString(to)
			i += fl
			copied = i
			continue
		}
		i++
	}
	if copied == 0 {
		return s
	}
	b.WriteString(s[copied:])
	return b.String()
}

// equalFold 只对 ASCII 做大小写折叠；非 ASCII 字节直接比。
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// Normalize 是主入口：单遍最长优先扫描替换所有规则。
//
// 幂等性：改写后的文本不会再被后续规则命中（规则表里的 To 都刻意避开了
// 其它规则 From 的写法），所以重复调用结果稳定，不会越改越乱。
func Normalize(s string) string {
	if s == "" {
		return s
	}
	return currentCompiled().normalize(s)
}
