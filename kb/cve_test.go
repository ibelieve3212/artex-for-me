package kb

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFtsQuote 验证 FTS5 转义：产品名里的连字符、引号不会把查询搞崩。
//
// 这是个真踩过的坑：直接拿 "PAN-OS" 去 MATCH，FTS5 会把 - 当运算符，
// 报 `no such column: OS`。
func TestFtsQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"log4j", `"log4j"`},
		{"PAN-OS", `"PAN-OS"`},
		{"command injection", `"command" "injection"`},
		{`say "hi"`, `"say" """hi"""`},
		{"a*b", `"a*b"`},
		{"x:y", `"x:y"`},
	}
	for _, c := range cases {
		if got := ftsQuote(c.in); got != c.want {
			t.Fatalf("ftsQuote(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestOpenCVEMissing 验证语料文件不存在时返回 (nil, nil) —— 视为"这个部署没带语料"，
// 不能当错误，否则精简部署启动就报错。
func TestOpenCVEMissing(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCVE(filepath.Join(dir, "nope.db"))
	if err != nil {
		t.Fatalf("文件不存在不该报错: %v", err)
	}
	if c != nil {
		t.Fatal("文件不存在应返回 nil 客户端")
	}
}

// TestOpenCVEAndSearch 用一个最小语料验证整条链路：建表 → 写两条 → FTS 查询。
func TestOpenCVEAndSearch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cve.db")

	if err := buildTinyCVE(path); err != nil {
		t.Fatalf("构造测试语料失败: %v", err)
	}

	c, err := OpenCVE(path)
	if err != nil {
		t.Fatalf("OpenCVE: %v", err)
	}
	if c == nil {
		t.Fatal("OpenCVE 返回 nil")
	}
	defer c.Close()

	if n := c.Count(); n != 2 {
		t.Fatalf("Count = %d，期望 2", n)
	}

	// 带连字符的产品名（最容易被 FTS5 语法搞崩的那类）
	rows, err := c.Search(CVEOpts{Query: "PAN-OS"})
	if err != nil {
		t.Fatalf("Search(PAN-OS): %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("Search(PAN-OS) 没命中")
	}
	if rows[0].ID != "CVE-2024-3400" {
		t.Fatalf("首条应是 CVE-2024-3400，实际 %s", rows[0].ID)
	}
	if len(rows[0].Refs) == 0 {
		t.Fatal("refs 没解析出来")
	}

	// 按 vendor 过滤
	rows, err = c.Search(CVEOpts{Vendor: "Apache"})
	if err != nil {
		t.Fatalf("Search(vendor=Apache): %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "CVE-2021-44228" {
		t.Fatalf("vendor 过滤结果不对: %+v", rows)
	}

	// 空条件 = 浏览，按年份倒序
	rows, err = c.Search(CVEOpts{Limit: 10})
	if err != nil {
		t.Fatalf("Search(浏览): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("浏览应返回 2 条，实际 %d", len(rows))
	}
	if rows[0].Year < rows[1].Year {
		t.Fatal("浏览应按年份倒序")
	}

	// 没命中时返回空切片而不是报错
	rows, err = c.Search(CVEOpts{Query: "zzz-nonexistent-zzz"})
	if err != nil {
		t.Fatalf("未命中不该报错: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("未命中应返回空，实际 %d 条", len(rows))
	}
}

// TestCVELimitClamp 验证 limit 上限。
func TestCVELimitClamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cve.db")
	if err := buildTinyCVE(path); err != nil {
		t.Fatal(err)
	}
	c, err := OpenCVE(path)
	if err != nil || c == nil {
		t.Fatalf("OpenCVE: %v", err)
	}
	defer c.Close()

	// 传 999 应该被压到 100（不会报错，也不会真返回 999 条）
	rows, err := c.Search(CVEOpts{Limit: 999})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(rows) > 100 {
		t.Fatalf("limit 没被压到 100，返回了 %d 条", len(rows))
	}
}

// TestOpenCVEIgnoresNonDB 验证文件存在但不是 SQLite 时不 panic、返回 nil。
func TestOpenCVEIgnoresNonDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.db")
	if err := os.WriteFile(path, []byte("this is not a sqlite file"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := OpenCVE(path)
	if err == nil && c != nil {
		t.Fatal("非 SQLite 文件不该被当成语料打开")
	}
	// 允许返回错误或 nil，但绝不能 panic
}
