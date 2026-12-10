package config

import "testing"

// TestDBBudgetDefaults 缺省必须是 12/36：合计 48 与拆分前的单池上限相同。
// 这条最容易被「顺手调大」破坏 —— 一旦总量变了，就不是隔离而是加连接，
// 早晚撞 PG 的 max_connections。
func TestDBBudgetDefaults(t *testing.T) {
	writeCfg(t, `{}`)
	b := DBBudgetPolicy()
	if b.API != 12 || b.Worker != 36 {
		t.Fatalf("缺省应为 12/36，实际 %d/%d", b.API, b.Worker)
	}
	if b.Total() != 48 {
		t.Fatalf("合计必须等于拆分前的单池上限 48，实际 %d", b.Total())
	}
	if !b.Split() {
		t.Fatal("缺省应拆成两个池")
	}
}

// TestDBBudgetFromFile 配置文件里的 runtime 段可调。
func TestDBBudgetFromFile(t *testing.T) {
	writeCfg(t, `{"runtime":{"db_max_conns_api":8,"db_max_conns_worker":24}}`)
	b := DBBudgetPolicy()
	if b.API != 8 || b.Worker != 24 {
		t.Fatalf("应为 8/24，实际 %d/%d", b.API, b.Worker)
	}
}

// TestDBBudgetLegacyTotalSplit 老的 ARTEX_DB_MAX_CONNS 表示「单池总上限」，
// 设了之后必须按 1:3 重新分配，且总量仍等于那个数 —— 不能两条语义打架。
func TestDBBudgetLegacyTotalSplit(t *testing.T) {
	writeCfg(t, `{}`)
	t.Setenv("ARTEX_DB_MAX_CONNS", "80")
	b := DBBudgetPolicy()
	if b.Total() != 80 {
		t.Fatalf("老开关设 80 时总量必须仍是 80，实际 %d", b.Total())
	}
	if b.API != 20 || b.Worker != 60 {
		t.Fatalf("1:3 应为 20/60，实际 %d/%d", b.API, b.Worker)
	}
}

// TestDBBudgetEnvOverridesAll 新开关优先于老开关（部署脚本混用时不至于失效）。
func TestDBBudgetEnvOverridesAll(t *testing.T) {
	writeCfg(t, `{}`)
	t.Setenv("ARTEX_DB_MAX_CONNS", "80")
	t.Setenv("ARTEX_PG_MAX_CONNS_API", "6")
	t.Setenv("ARTEX_PG_MAX_CONNS_WORKER", "18")
	b := DBBudgetPolicy()
	if b.API != 6 || b.Worker != 18 {
		t.Fatalf("新开关应覆盖老开关，实际 %d/%d", b.API, b.Worker)
	}
}

// TestDBBudgetWorkerZeroMeansSinglePool 把 worker 设 0 = 退回单池，
// 给「只想跑一个小实例」或排障时用。
func TestDBBudgetWorkerZeroMeansSinglePool(t *testing.T) {
	writeCfg(t, `{}`)
	t.Setenv("ARTEX_PG_MAX_CONNS_WORKER", "0")
	b := DBBudgetPolicy()
	if b.Split() {
		t.Fatal("worker=0 时不应拆池")
	}
}

// TestDBBudgetAPIFloor API 侧下限 2 条：拆了但只给 1 条等于没拆
// （一条查询和一条事务会互相等死）。
func TestDBBudgetAPIFloor(t *testing.T) {
	writeCfg(t, `{}`)
	t.Setenv("ARTEX_PG_MAX_CONNS_API", "1")
	b := DBBudgetPolicy()
	if b.API < 2 {
		t.Fatalf("API 下限应为 2，实际 %d", b.API)
	}
}
