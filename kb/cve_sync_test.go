package kb

import (
	"database/sql"
	"encoding/json"
	"testing"
)

// TestNVDParsing 验证 NVD 响应能转成表里要的字段。
//
// 用的是 NVD 真实响应摘出来的片段，重点验三件事：
//   - 描述取 en
//   - 日期从美式 "01/02/2006 15:04:05" 转成 2006-01-02
//   - 厂商/产品从 CPE 字符串里抠得出来
func TestNVDParsing(t *testing.T) {
	raw := `{
      "id": "CVE-2024-3400",
      "published": "04/12/2024 16:15:08",
      "lastModified": "2024-05-01T10:00:00.000",
      "descriptions": [
        {"lang": "es", "value": "descartar"},
        {"lang": "en", "value": "A command injection vulnerability in PAN-OS GlobalProtect."}
      ],
      "references": [
        {"url": "https://security.paloaltonetworks.com/CVE-2024-3400"},
        {"url": "https://unit42.paloaltonetworks.com/cve-2024-3400/"}
      ],
      "configurations": [{
        "nodes": [{
          "cpeMatch": [
            {"criteria": "cpe:2.3:o:paloaltonetworks:pan-os:*:*:*:*:*:*:*:*"},
            {"criteria": "cpe:2.3:a:paloaltonetworks:globalprotect:*:*:*:*:*:*:*:*"}
          ]
        }]
      }]
    }`

	var c struct {
		ID           string `json:"id"`
		Published    string `json:"published"`
		LastModified string `json:"lastModified"`
		Descriptions []struct {
			Lang  string `json:"lang"`
			Value string `json:"value"`
		} `json:"descriptions"`
		References []struct {
			URL string `json:"url"`
		} `json:"references"`
		Configurations []struct {
			Nodes []struct {
				CPEMatch []struct {
					Criteria string `json:"criteria"`
				} `json:"cpeMatch"`
			} `json:"nodes"`
		} `json:"configurations"`
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	rec, ok := nvdToRecord(c)
	if !ok {
		t.Fatal("nvdToRecord 返回 false")
	}
	if rec.id != "CVE-2024-3400" {
		t.Fatalf("id = %s", rec.id)
	}
	if rec.year != 2024 {
		t.Fatalf("year = %d", rec.year)
	}
	if rec.published != "2024-04-12" {
		t.Fatalf("published = %q，期望 2024-04-12（美式日期要转对）", rec.published)
	}
	if rec.desc == "" || rec.desc == "descartar" {
		t.Fatalf("desc 取错了语种: %q", rec.desc)
	}
	if rec.vendor != "paloaltonetworks" {
		t.Fatalf("vendor = %q", rec.vendor)
	}
	if rec.products == "" {
		t.Fatal("products 为空，CPE 没抠出来")
	}
	var refs []string
	if err := json.Unmarshal([]byte(rec.refs), &refs); err != nil || len(refs) != 2 {
		t.Fatalf("refs 解析失败: %v %v", rec.refs, err)
	}
}

// TestNVDNoDescription 验证没有描述时返回 false（跳过，不写空条目）。
func TestNVDNoDescription(t *testing.T) {
	var c struct {
		ID           string `json:"id"`
		Published    string `json:"published"`
		LastModified string `json:"lastModified"`
		Descriptions []struct {
			Lang  string `json:"lang"`
			Value string `json:"value"`
		} `json:"descriptions"`
		References []struct {
			URL string `json:"url"`
		} `json:"references"`
		Configurations []struct {
			Nodes []struct {
				CPEMatch []struct {
					Criteria string `json:"criteria"`
				} `json:"cpeMatch"`
			} `json:"nodes"`
		} `json:"configurations"`
	}
	c.ID = "CVE-2024-0001"
	c.Descriptions = nil
	if _, ok := nvdToRecord(c); ok {
		t.Fatal("没描述应该返回 false")
	}
}

// TestUpsertCVEUpdatesFTS 验证写入后 FTS 能查到、更新后索引跟着变。
func TestUpsertCVEUpdatesFTS(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/cve.db"
	if err := buildTinyCVE(path); err != nil {
		t.Skipf("建库失败（可能本机 SQLite 无 FTS5）: %v", err)
	}

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// 新增一条
	rec := cveRecord{
		id: "CVE-2026-1111", year: 2026,
		vendor: "acme", products: "widget", published: "2026-10-01",
		desc: "A remote code execution in Acme Widget server.",
		refs: `["https://example.com/1"]`,
	}
	if err := upsertCVE(t.Context(), db, rec); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	// 能查到
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM cve_fts WHERE cve_fts MATCH '"Acme"'`).Scan(&n); err != nil {
		t.Fatalf("FTS 查询: %v", err)
	}
	if n != 1 {
		t.Fatalf("FTS 命中 %d 条，期望 1", n)
	}

	// 改描述后，旧词查不到、新词查得到（证明索引被正确替换了）
	rec.desc = "A path traversal in Acme Widget plugin."
	if err := upsertCVE(t.Context(), db, rec); err != nil {
		t.Fatalf("第二次 upsert: %v", err)
	}
	var oldHit int
	if err := db.QueryRow(`SELECT count(*) FROM cve_fts WHERE cve_fts MATCH '"execution"'`).Scan(&oldHit); err != nil {
		t.Fatalf("查旧词: %v", err)
	}
	if oldHit != 0 {
		t.Fatalf("旧描述的词还能查到（索引没更新），命中 %d", oldHit)
	}
	var newHit int
	if err := db.QueryRow(`SELECT count(*) FROM cve_fts WHERE cve_fts MATCH '"traversal"'`).Scan(&newHit); err != nil {
		t.Fatalf("查新词: %v", err)
	}
	if newHit != 1 {
		t.Fatalf("新描述的词查不到，命中 %d", newHit)
	}
}
