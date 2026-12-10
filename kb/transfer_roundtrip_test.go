package kb

import (
	"testing"
)

// 这组测试锁住「导出 → 导入」的字段对称性。
//
// 背景（实测踩到的两个真缺陷，都是本轮修的）：
//
//  1. Export 的 SELECT 不取 engagement_id/engagement_name/asset_target，
//     而 Import 走 Add(Manual=false) 的严格校验要求这两项 —— 于是自己导出的
//     bundle 导回自己一条都过不去（9580 条全 failed）。
//  2. polarity 存在 ARTEX 侧的 sidecar（不在 poc 表），以前也不导出，
//     导致 context（资料类）条目导入后被判「实测类必须 verified」。
func TestExportCarriesEngagementAndAssetTarget(t *testing.T) {
	c, _ := newTestKB(t)

	b, err := c.Export(ExportOptions{IncludeContent: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}

	byCode := map[string]ExportEntry{}
	for _, e := range b.Entries {
		byCode[e.Code] = e
	}

	e, ok := byCode["1panel-面板登录验证码绕过"]
	if !ok {
		t.Fatalf("导出里没有这条 fixture 条目，实际有 %d 条", len(b.Entries))
	}
	if e.EngagementName != "bzp88" {
		t.Errorf("engagement_name = %q，期望 bzp88（导出丢了发现来源）", e.EngagementName)
	}
	if e.AssetTarget != "bzp88.com" {
		t.Errorf("asset_target = %q，期望 bzp88.com（导出丢了目标资产）", e.AssetTarget)
	}
}

// 语料里绝大多数条目没有 engagement/asset_target（本次实测 9580 条里只有 9 条有）。
// 导入必须能把它们搬进去，而不是因为「缺少必填项」全判死。
func TestImportAcceptsEntriesWithoutEngagement(t *testing.T) {
	src, _ := newTestKB(t)
	b, err := src.Export(ExportOptions{IncludeContent: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	// 清掉来源字段，模拟早期语料。
	for i := range b.Entries {
		b.Entries[i].EngagementID = ""
		b.Entries[i].EngagementName = ""
		b.Entries[i].AssetTarget = ""
	}

	dst, _ := newTestKB(t)
	res, err := dst.Import(b, ImportOptions{Overwrite: true})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.Failed != 0 {
		t.Errorf("failed = %d，期望 0（缺 engagement/asset_target 不应阻断导入）；前 3 条错误: %v",
			res.Failed, firstN(res.Errors, 3))
	}
	if res.Total != len(b.Entries) {
		t.Errorf("total = %d，期望 %d", res.Total, len(b.Entries))
	}
	var n int
	if err := dst.db.QueryRow(`SELECT COUNT(1) FROM poc WHERE code = ?`,
		"1panel-面板登录验证码绕过").Scan(&n); err != nil {
		t.Fatalf("回查导入结果: %v", err)
	}
	if n == 0 {
		t.Error("导入后库里没有这条条目")
	}
}

// polarity 走 sidecar，导出必须带上，否则 context 类条目导入后被当成实测类拒绝。
func TestExportCarriesPolarity(t *testing.T) {
	c, _ := newTestKB(t)
	// MetaStore 平时由 server 注入（server/kb_backfill.go: s.m.pg），
	// 单测里得自己给一个，否则 c.meta 是 nil，SaveKB 直接空指针。
	c.SetMetaStore(newMemMeta())
	if err := c.meta.SaveKB("phpwind-7.3.2-后台-getshell", "context", ""); err != nil {
		t.Fatalf("SaveKB: %v", err)
	}

	b, err := c.Export(ExportOptions{IncludeContent: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	for _, e := range b.Entries {
		if e.Code == "phpwind-7.3.2-后台-getshell" {
			if e.Polarity != "context" {
				t.Errorf("polarity = %q，期望 context（sidecar 未随导出带上）", e.Polarity)
			}
			return
		}
	}
	t.Fatal("导出里找不到该条目")
}

func firstN(ss []string, n int) []string {
	if len(ss) < n {
		return ss
	}
	return ss[:n]
}

// memMeta 是 MetaStore 的内存实现，只为单测服务。
type memMeta struct{ m map[string]Meta }

func newMemMeta() *memMeta { return &memMeta{m: map[string]Meta{}} }

func (x *memMeta) LookupKB(codes []string) (map[string]Meta, error) {
	out := map[string]Meta{}
	for _, c := range codes {
		if m, ok := x.m[c]; ok {
			out[c] = m
		}
	}
	return out, nil
}

func (x *memMeta) SaveKB(code, polarity, category string) error {
	m := x.m[code]
	if polarity != "" {
		m.Polarity = polarity
	}
	if category != "" {
		m.Category = category
	}
	x.m[code] = m
	return nil
}
