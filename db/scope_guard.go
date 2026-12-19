package db

// 任务资产范围的归属校验（治「打着打着打到别的网站去了」）。
//
// 事故形态：
//
//	worker 访问主站 → 页面里有第三方资源（min.io 的 JS、CDN、外链文档、
//	统计像素）→ worker 顺手登记成 endpoint 资产 → AddAutoScope 无条件把它
//	写进 task_scope → planner 看到「新资产在范围内」→ 派意图去打
//	→ 雪球，几十轮后主目标早被忘掉。
//
// 上游实测：607 的 auto 范围 24 条（基线只有 cc.v6x8.com 一条，混进
// play.min.io）；614 auto 161 条 / 基线 4 条；616 auto 157 条 / 基线 1 条。
//
// 修法：自动入范围必须**归属于基线**。基线 = 该任务里 source 为 agent/manual
// 的那几条（用户填的、或创建时 seed 的），它们不会被 auto 污染，拿它当判据
// 是稳的。归属只有三种成立方式：
//
//	1. 域名同根域（admin.v6x8.com ⊂ v6x8.com）
//	2. 域名等于基线里的某条子域
//	3. IP 落在基线网段里
//
// 不满足就**直接丢弃这次自动入范围** —— 资产本身仍留在 assets 表里
// （worker 可以引用它做情报分析），只是不再被当成攻击目标。

import (
	"log"
	"net"
	"os"
	"strings"
)

// publicHostSuffixes 是「一定是公共设施、绝不可能是客户自己资产」的根域。
//
// 即使某个任务真把这类域写进了基线（比如用户就是要测 MinIO 本身），自动扩展
// 时也照样跳过 —— 从它们身上顺手牵出来的外链几乎不可能是目标。
//
// 只收确定的。像 cloudflare.com 可以收：客户可能真有 CF 代理的站，但客户的
// 资产是自己的域名，不是 cloudflare.com 本身。
var publicHostSuffixes = []string{
	// 对象存储 / 静态资源
	"min.io", "amazonaws.com", "aliyuncs.com", "myqcloud.com", "qiniucdn.com",
	"bcebos.com", "jdcloud-oss.com", "upyun.com", "cloudfront.net",
	// 代码托管 / 文档
	"github.com", "githubusercontent.com", "gitlab.com", "gitee.com",
	"readthedocs.io", "npmjs.com", "npmjs.org", "pypi.org", "golang.org",
	"mozilla.org", "w3.org", "schema.org", "json-schema.org",
	// CDN / 前端库
	"cdnjs.cloudflare.com", "jsdelivr.net", "unpkg.com", "bootstrapcdn.com",
	"googleapis.com", "gstatic.com", "fontawesome.com",
	// 分析 / 追踪 / 广告
	"google-analytics.com", "googletagmanager.com", "doubleclick.net",
	"facebook.net", "hotjar.com", "sentry.io", "segment.io",
	// 通用大厂
	"google.com", "microsoft.com", "apple.com", "adobe.com", "oracle.com",
	"cloudflare.com", "akamai.net", "fastly.net",
	// 证书 / 时间等基础设施
	"letsencrypt.org", "digicert.com", "sectigo.com",
}

// isPublicHost 判断域名是否属于公共基础设施。
func isPublicHost(domain string) bool {
	d := DomainKey(domain)
	if d == "" {
		return false
	}
	for _, suf := range publicHostSuffixes {
		if d == suf || strings.HasSuffix(d, "."+suf) {
			return true
		}
	}
	return false
}

// IsPublicHost 判断域名是否属于公共基础设施（云厂商 / CDN / 代码托管 / 分析服务等）。
// 供归属校验与 Planner 范围自动授权护栏共用，避免误把公共设施域名放进任务范围。
func IsPublicHost(domain string) bool {
	return isPublicHost(domain)
}

// baseScopes 取该任务的基线范围（非 auto 的那些）。
//
// 只有 agent / manual / auto_approved 算基线：agent 是 planner 调 add_task_scope 登记的，
// manual 是用户在界面上手填或批准的，auto_approved 是经护栏自动放行的 planner 申请。
// auto 是自己长出来的，不能拿它当判据 —— 否则污染过的范围会自我确认。
func (s *AssetStore) baseScopes(taskID int64) ([]TaskScope, error) {
	rows, err := s.db.Query(`
SELECT id, task_id, kind, COALESCE(domain,''), COALESCE(net::text,''), COALESCE(source,''), COALESCE(company_id,0)
FROM task_scope
WHERE task_id=$1 AND source IN ('agent','manual','auto_approved')`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TaskScope, 0, 8)
	for rows.Next() {
		var ts TaskScope
		var companyID int64
		if err := rows.Scan(&ts.ID, &ts.TaskID, &ts.Kind, &ts.Domain, &ts.Net, &ts.Source, &companyID); err != nil {
			return nil, err
		}
		if companyID > 0 {
			ts.CompanyID = &companyID
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}

// expandCompanyScopes 把基线里的 kind=company 行展开成公司名下的域名/网段。
//
// 为什么必须展开：企业功能建任务时只写一行 kind=company（db/tasks.go 的
// insertTaskCompanies），而 loadScopeBases 只认 root_domain/subdomain/ip/cidr。
// 不展开的话，一个「关联了企业」的任务看到的基线是空的 —— 归属校验对所有资产
// 都判 false，自动入范围一条都写不进去，而且因为 len(bases)!=0 连「没有基线」
// 那条日志都不打，完全静默。
func (s *AssetStore) expandCompanyScopes(bases []TaskScope) ([]TaskScope, error) {
	ids := make([]int64, 0, 4)
	for _, b := range bases {
		if b.Kind == "company" && b.CompanyID != nil && *b.CompanyID > 0 {
			ids = append(ids, *b.CompanyID)
		}
	}
	if len(ids) == 0 {
		return bases, nil
	}
	rows, err := s.db.Query(`
SELECT kind, COALESCE(domain,''), COALESCE(net::text,'')
FROM company_scope WHERE company_id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := bases
	for rows.Next() {
		var kind, domain, netVal string
		if err := rows.Scan(&kind, &domain, &netVal); err != nil {
			return nil, err
		}
		switch kind {
		case "domain":
			if domain != "" {
				out = append(out, TaskScope{Kind: "root_domain", Domain: domain, Source: "manual"})
			}
		case "ip":
			if netVal != "" {
				out = append(out, TaskScope{Kind: "ip", Net: netVal, Source: "manual"})
			}
		case "cidr":
			if netVal != "" {
				out = append(out, TaskScope{Kind: "cidr", Net: netVal, Source: "manual"})
			}
		}
	}
	return out, rows.Err()
}

// taskBaseBases 读基线并展开企业范围。second 返回值是「有没有基线行」——
// 区分「一行没有」和「有行但判据为空」，两者的日志不一样。
func (s *AssetStore) taskBaseBases(taskID int64) ([]TaskScope, int, error) {
	bases, err := s.baseScopes(taskID)
	if err != nil {
		return nil, 0, err
	}
	if len(bases) == 0 {
		return nil, 0, nil
	}
	expanded, err := s.expandCompanyScopes(bases)
	if err != nil {
		return nil, len(bases), err
	}
	return expanded, len(bases), nil
}

// scopeBases 是从基线里抽出来的、可比较的判据。
type scopeBases struct {
	roots map[string]bool // 根域
	hosts map[string]bool // 基线里点名的具体子域
	nets  []*net.IPNet    // 网段
}

func loadScopeBases(bases []TaskScope) scopeBases {
	sb := scopeBases{roots: map[string]bool{}, hosts: map[string]bool{}}
	for _, b := range bases {
		switch b.Kind {
		case "root_domain":
			if root, _ := RootDomain(b.Domain); root != "" {
				sb.roots[root] = true
			}
		case "subdomain":
			// 子域基线 → 它的根域也认可：测 cc.v6x8.com 时顺手发现
			// api.v6x8.com 是正常横向，不算跑偏。
			if root, _ := RootDomain(b.Domain); root != "" {
				sb.roots[root] = true
			}
			if d := DomainKey(b.Domain); d != "" {
				sb.hosts[d] = true
			}
		case "ip", "cidr":
			if n := parseScopeCIDR(b.Net); n != nil {
				sb.nets = append(sb.nets, n)
			}
		}
	}
	return sb
}

// belongs 判断新发现的域名/IP 是否归属于基线。
func (sb scopeBases) belongs(domain, ip string) bool {
	if d := DomainKey(domain); d != "" {
		if sb.hosts[d] {
			return true
		}
		// domain 参数里可能是个 IP 字面量（AddAutoScope 的 endpoint 分支就是
		// 从 host 里取的），这时要按网段比而不是当域名比。
		if parsed := net.ParseIP(d); parsed != nil {
			for _, n := range sb.nets {
				if n.Contains(parsed) {
					return true
				}
			}
			return false
		}
		if root, _ := RootDomain(d); root != "" && sb.roots[root] {
			return true
		}
	}
	if ipAddr := strings.TrimSpace(ip); ipAddr != "" {
		if parsed := net.ParseIP(ipAddr); parsed != nil {
			for _, n := range sb.nets {
				if n.Contains(parsed) {
					return true
				}
			}
		}
	}
	return false
}

// parseScopeCIDR 把 task_scope.net 解析成网段；裸 IP 按 /32 或 /128 处理。
func parseScopeCIDR(s string) *net.IPNet {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if _, n, err := net.ParseCIDR(s); err == nil {
		return n
	}
	if ip := net.ParseIP(s); ip != nil {
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
	}
	return nil
}

// autoScopeAllowed 判定「这条自动入范围该不该放行」。
//
// 三个否决，顺序有意义：
//  1. 公共基础设施：无论基线是什么都拒，最便宜也最确定。
//  2. 读不到基线：fail-closed。DB 抖动不能当成「没有范围」放行，否则抖动
//     期间就是一轮污染。
//  3. 没有基线：也 fail-closed。老任务/手建任务常常一行 scope 都没有，
//     以前这种任务直接放行，等于「0 条基线 / N 条 auto」，607 那套污染
//     原样复现且毫无迹象。现在改成不放行 + 打一条日志说明怎么修 ——
//     任务本身照常跑，只是覆盖面不再无限膨胀。
func (s *AssetStore) autoScopeAllowed(taskID int64, assetType, domain, rawURL, ip string) bool {
	host := strings.TrimSpace(domain)
	if host == "" && rawURL != "" {
		host, _, _ = parseURL(normalizeURL(rawURL))
	}
	host = DomainKey(host)
	targetIP := strings.TrimSpace(ip)

	if isPublicHost(host) {
		return false
	}

	bases, rows, err := s.taskBaseBases(taskID)
	if err != nil {
		log.Printf("[scope] 任务 %d 读基线失败，本次不放行自动入范围: %v", taskID, err)
		return false
	}
	if rows == 0 {
		log.Printf("[scope] 任务 %d 没有任何基线（task_scope 里 source=agent/manual 为空），"+
			"自动入范围已停用。需要在任务详情 → 测试范围 里补一条根域/子域再继续。", taskID)
		return false
	}

	return loadScopeBases(bases).belongs(host, targetIP)
}

// cSegment24 把 IP 折成 /24（IPv6 折 /64），用于把「范围内一条 IP」归纳成
// 「一个网段」—— 待授权队列按段给人看，不按单条 IP 刷屏。
func cSegment24(ip string) string {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return ""
	}
	if v4 := parsed.To4(); v4 != nil {
		m := net.CIDRMask(24, 32)
		return (&net.IPNet{IP: v4.Mask(m), Mask: m}).String()
	}
	m := net.CIDRMask(64, 128)
	return (&net.IPNet{IP: parsed.Mask(m), Mask: m}).String()
}

// lastIPOf 取网段的最后一个地址。
func lastIPOf(n *net.IPNet) net.IP {
	ip := n.IP.Mask(n.Mask)
	out := make(net.IP, len(ip))
	for i := range ip {
		out[i] = ip[i] | ^n.Mask[i]
	}
	return out
}

// netContainsNet 判断 outer 是否完整包住 inner。
//
// 为什么不能用「inner 的第一个地址落在 outer 里」代替：10.0.188.0/16 的
// 第一个地址是 10.0.188.0，落在基线 10.0.188.0/24 里，但 /16 实际是
// 10.0.0.0/16（65536 个地址），基线只有 256 个 —— 那是放宽 256 倍，不是收紧。
// 必须连末地址一起验，且 inner 的掩码不能比 outer 宽。
func netContainsNet(outer, inner *net.IPNet) bool {
	if outer == nil || inner == nil {
		return false
	}
	oOnes, oBits := outer.Mask.Size()
	iOnes, iBits := inner.Mask.Size()
	if oBits != iBits || oBits == 0 || iOnes < oOnes {
		return false
	}
	return outer.Contains(inner.IP.Mask(inner.Mask)) && outer.Contains(lastIPOf(inner))
}

// AssetOutOfScope 是一条越界资产摘要，供上层拒绝派发时展示。
type AssetOutOfScope struct {
	ID     int64  `json:"id"`
	Type   string `json:"type"`
	Domain string `json:"domain,omitempty"`
	IP     string `json:"ip,omitempty"`
}

// debugScopeGuard 是排障开关（ARTEX_SCOPE_DEBUG=1），打归属判据的明细。
var debugScopeGuard = os.Getenv("ARTEX_SCOPE_DEBUG") == "1"

// AssetsOutsideScope 返回给定资产里不属于该任务基线的那些。
//
// 这是归属校验的第二道：autoScopeAllowed 只管「要不要写进 task_scope」，
// 但 planner 仍然可以 add_intent(asset_ids=[越界资产]) 把活派给 worker ——
// 资产图是全局共享的，越界资产照样在 assets 表里看得见。派发端必须再查一次，
// 否则漂移照样复现。
//
// 任务没有基线时返回空，保持老行为：这类任务本来就靠 worker 自己摸范围。
func (s *AssetStore) AssetsOutsideScope(taskID int64, assetIDs []int64) ([]AssetOutOfScope, error) {
	if taskID <= 0 || len(assetIDs) == 0 {
		return nil, nil
	}
	bases, rows, err := s.taskBaseBases(taskID)
	if err != nil {
		return nil, err
	}
	if rows == 0 {
		return nil, nil
	}
	sb := loadScopeBases(bases)
	if debugScopeGuard {
		log.Printf("[scope-debug] 任务 %d 基线 %d 条 roots=%v nets=%d",
			taskID, len(bases), sb.roots, len(sb.nets))
		for _, b := range bases {
			log.Printf("[scope-debug]   kind=%s domain=%q net=%q source=%s", b.Kind, b.Domain, b.Net, b.Source)
		}
	}

	assets, err := s.GetByIDs(assetIDs)
	if err != nil {
		return nil, err
	}
	out := make([]AssetOutOfScope, 0, 4)
	for _, a := range assets {
		if isPublicHost(a.Domain) || !sb.belongs(a.Domain, a.IP) {
			out = append(out, AssetOutOfScope{ID: a.ID, Type: a.Type, Domain: a.Domain, IP: a.IP})
		}
	}
	return out, nil
}

// ScopeBelongsToBase 判断一条「准备加进 task_scope 的条目」是否归属于现有基线。
//
// 用途：add_task_scope 是 planner 主动扩大范围的工具，写的是 source='agent' ——
// 而 agent 行正是 autoScopeAllowed 认定的可信基线，等于 planner 可以自己给
// 自己发通行证。所以跨根域/跨网段的扩容要走人工审批。
//
// 例外：任务还没有任何基线时放行 —— 那是任务的**第一次**划范围。seed 只创建
// 站点不写 task_scope，基线严格来说就是 planner 第一次调 add_task_scope 时
// 建立的。这里不放行的话新任务永远建不了基线，后面所有校验都没参照。
func (s *AssetStore) ScopeBelongsToBase(taskID int64, kind, value string) bool {
	if taskID <= 0 {
		return false
	}
	bases, err := s.baseScopes(taskID)
	if err != nil {
		return false // 读不到 → 保守，走审批
	}
	if len(bases) == 0 {
		return true
	}
	sb := loadScopeBases(bases)

	switch kind {
	case "root_domain", "subdomain":
		return sb.belongs(value, "")
	case "ip", "cidr":
		// 必须「完整落在」基线某个网段里。只看第一个地址会被超级网段绕过：
		// 基线 10.0.188.0/24 时申请 10.0.188.0/16，首地址在基线内 → 放行，
		// 实际范围变成 65536 个地址。
		want := parseScopeCIDR(value)
		if want == nil {
			return false
		}
		for _, n := range sb.nets {
			if netContainsNet(n, want) {
				return true
			}
		}
		return false
	case "company", "icp", "keyword":
		// 这三类无法用域名/网段比对，一律走审批。
		return false
	}
	return false
}

// BaseScopesForGuard 暴露基线范围给上层（server 的待授权登记要用同一套判据）。
func (s *AssetStore) BaseScopesForGuard(taskID int64) ([]TaskScope, error) {
	return s.baseScopes(taskID)
}

// ScopeSegmentsOutsideBase 把一批 IP 里不属于基线的那些按 /24 聚合。
// 用于被动发现的重点：范围外的新网段要人批才能进去。
func (s *AssetStore) ScopeSegmentsOutsideBase(bases []TaskScope, ips []string) []string {
	if len(bases) == 0 || len(ips) == 0 {
		return nil
	}
	sb := loadScopeBases(bases)
	seen := map[string]bool{}
	var out []string
	for _, ip := range ips {
		if net.ParseIP(strings.TrimSpace(ip)) == nil {
			continue
		}
		if sb.belongs("", ip) {
			continue
		}
		seg := cSegment24(ip)
		if seg == "" || seen[seg] {
			continue
		}
		seen[seg] = true
		out = append(out, seg)
	}
	return out
}

// ScopeOverviewRow 是 planner 态势里的一行「本任务测试范围」。
//
// kind=company 的行把公司名下范围展开进 CompanyScope / CompanyKeywords，
// 因为只显示一行「关联企业 X」planner 无从判断能打什么；展开后它才知道
// 这家公司名下有哪几个域、哪几段网。
type ScopeOverviewRow struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Value     string `json:"value,omitempty"`
	Source    string `json:"source,omitempty"`
	Reason    string `json:"reason,omitempty"`
	CompanyID *int64 `json:"company_id,omitempty"`
	Company   string `json:"company_name,omitempty"`
	// CompanyScope 是展开后的公司范围规则（kind + value 一行一条）。
	CompanyScope []map[string]any `json:"company_scope,omitempty"`
	// CompanyKeywords 单独列出：关键词是公司归属判据，不是可打的目标。
	CompanyKeywords []string `json:"company_keywords,omitempty"`
}

// ScopeOverview 返回任务范围的展示视图（含企业范围展开），供 graph_overview
// 的 coverage.scope 使用。与 baseScopes 的区别：这里不过滤 source，auto 长出来
// 的范围也要显示 —— planner 需要知道系统已经替他放开了哪些网段。
func (s *AssetStore) ScopeOverview(taskID int64) ([]ScopeOverviewRow, error) {
	if taskID <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`
SELECT ts.id, ts.kind, COALESCE(ts.domain,''), COALESCE(ts.net::text,''), COALESCE(ts.value,''),
       COALESCE(ts.source,''), COALESCE(ts.reason,''), COALESCE(ts.company_id,0), COALESCE(c.name,'')
FROM task_scope ts
LEFT JOIN companies c ON c.id = ts.company_id
WHERE ts.task_id = $1
ORDER BY ts.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ScopeOverviewRow{}
	companyIDs := []int64{}
	for rows.Next() {
		var r ScopeOverviewRow
		var domain, netVal, value string
		var companyID int64
		if err := rows.Scan(&r.ID, &r.Kind, &domain, &netVal, &value, &r.Source, &r.Reason, &companyID, &r.Company); err != nil {
			return nil, err
		}
		if companyID > 0 {
			cid := companyID
			r.CompanyID = &cid
		}
		switch r.Kind {
		case "root_domain", "subdomain":
			r.Value = domain
		case "ip":
			r.Value = hostAddrOf(netVal)
		case "cidr":
			r.Value = netVal
		default:
			r.Value = value
		}
		if r.Kind == "company" && r.CompanyID != nil && *r.CompanyID > 0 {
			companyIDs = append(companyIDs, *r.CompanyID)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(companyIDs) == 0 {
		return out, nil
	}

	// 一次性取回所有关联企业的范围规则，按 company_id 归组。
	// 取 raw 而不是规范化后的 domain/net/value：态势是给人/模型看的，
	// 「京 ICP 备 3 号」比「京icp备3号」可读；匹配用的规范化值在库内另存，
	// 这里不需要重复它的取舍。
	cs, err := s.db.Query(`
SELECT company_id, kind, COALESCE(NULLIF(raw,''), COALESCE(domain,''), COALESCE(net::text,''), COALESCE(value,''))
FROM company_scope WHERE company_id = ANY($1::bigint[]) ORDER BY company_id, id`, companyIDs)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	type rule struct{ kind, value string }
	byCompany := map[int64][]rule{}
	for cs.Next() {
		var cid int64
		var kind, raw string
		if err := cs.Scan(&cid, &kind, &raw); err != nil {
			return nil, err
		}
		v := raw
		// 单主机在库里存成 /128（IPv6）或 /32（IPv4），展示时去掉 ——
		// planner 看的是「这台机器」，不是「一个只含它自己的网段」。
		if kind == "ip" {
			v = hostAddrOf(v)
		}
		if v == "" {
			continue
		}
		byCompany[cid] = append(byCompany[cid], rule{kind: kind, value: v})
	}
	if err := cs.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].CompanyID == nil {
			continue
		}
		for _, r := range byCompany[*out[i].CompanyID] {
			out[i].CompanyScope = append(out[i].CompanyScope, map[string]any{"kind": r.kind, "value": r.value})
			if r.kind == "keyword" {
				out[i].CompanyKeywords = append(out[i].CompanyKeywords, r.value)
			}
		}
	}
	return out, nil
}

// hostAddrOf 把单主机 CIDR 还原成裸地址（/128 与 /32 都去掉），其余原样返回。
func hostAddrOf(v string) string {
	if i := strings.LastIndexByte(v, '/'); i > 0 {
		cidr := v[i+1:]
		if cidr == "128" || cidr == "32" {
			return v[:i]
		}
	}
	return v
}
