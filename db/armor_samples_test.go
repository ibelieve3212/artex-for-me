package db

import (
	"os"
	"testing"
)

// 表里有行时才触发的 bug：hits 是 TEXT[]，直接扫进 []string 报 unsupported Scan。
func TestListRefusalSamplesWithRows(t *testing.T) {
	dsn := os.Getenv("ARTEX_TEST_DSN")
	if dsn == "" {
		t.Skip("无 DSN")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("连库失败: %v", err)
	}
	defer d.DB.Close()
	// refusal_samples 不在 schema.sql 里，由 server 启动时的 EnsureArmorTables 建。
	// 单跑 db 测试时表可能不存在 —— 这里主动建，让用例不依赖 server 是否跑过。
	if err := d.EnsureArmorTables(); err != nil {
		t.Fatalf("建破甲表失败: %v", err)
	}

	// 造两行，模拟真实样本
	var ids []int64
	for _, h := range [][]string{{"命中词A", "命中词B"}, {}} {
		var id int64
		if err := d.QueryRow(`INSERT INTO refusal_samples(text_head,hits,rounds,model,agent_key)
			VALUES('测试拒答',$1,$2,'m','k') RETURNING id`, h, len(h)).Scan(&id); err != nil {
			t.Fatalf("插样本失败: %v", err)
		}
		ids = append(ids, id)
	}
	defer func() {
		for _, id := range ids {
			d.Exec(`DELETE FROM refusal_samples WHERE id=$1`, id)
		}
	}()

	rows, err := d.ListRefusalSamples(10)
	if err != nil {
		t.Fatalf("读样本失败（这就是线上那个 500）: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("读出 %d 条，期望至少 2", len(rows))
	}
	// 找刚造的那两条
	var foundTwo, foundEmpty bool
	for _, r := range rows {
		if r.TextHead != "测试拒答" {
			continue
		}
		if len(r.Hits) == 2 && r.Hits[0] == "命中词A" && r.Hits[1] == "命中词B" {
			foundTwo = true
		}
		if len(r.Hits) == 0 {
			foundEmpty = true
		}
	}
	if !foundTwo {
		t.Error("两元素数组没解析对")
	}
	if !foundEmpty {
		t.Error("空数组没解析成空切片")
	}
	t.Logf("读出 %d 条，hits 解析正常", len(rows))
}
