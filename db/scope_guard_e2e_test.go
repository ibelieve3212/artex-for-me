package db

import (
	"os"
	"testing"
)

// ensureTestTask 造一条任务（task_scope 有外键到 tasks）。
func ensureTestTask(t *testing.T, d *DB, taskID int64) {
	t.Helper()
	d.DB.Exec(`DELETE FROM task_scope WHERE task_id=$1`, taskID)
	d.DB.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
	d.DB.Exec(`DELETE FROM explorations WHERE id=$1`, taskID)
	if _, err := d.DB.Exec(`INSERT INTO explorations(id, goal) VALUES($1,'scope guard test')
		ON CONFLICT (id) DO NOTHING`, taskID); err != nil {
		t.Fatalf("建 exploration 失败: %v", err)
	}
	if _, err := d.DB.Exec(`INSERT INTO tasks(id, description, goal, exploration_id)
		VALUES($1,'','scope guard test',$1) ON CONFLICT (id) DO NOTHING`, taskID); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
}

func dropTestTask(d *DB, taskID int64) {
	d.DB.Exec(`DELETE FROM task_scope WHERE task_id=$1`, taskID)
	d.DB.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
	d.DB.Exec(`DELETE FROM explorations WHERE id=$1`, taskID)
}

// 需要真 PG（ARTEX_PG_DSN 或 ARTEX_TEST_DSN），没有就跳过 —— 与仓库里其他
// 环境依赖测试一致。这里要验的是「真的没写进表」，纯函数测试做不到。
func TestAddAutoScopeRejectsThirdParty(t *testing.T) {
	dsn := os.Getenv("ARTEX_TEST_DSN")
	if dsn == "" {
		dsn = os.Getenv("ARTEX_PG_DSN")
	}
	if dsn == "" {
		t.Skip("无 DSN，跳过（需要真 PG 才能验落表行为）")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("连库失败: %v", err)
	}
	defer d.DB.Close()
	as := d.Assets()

	const taskID = int64(970101)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	// 基线：只认 v6x8.com 这一个根域（用户/planner 登记，source=agent）
	if _, err := d.DB.Exec(`INSERT INTO task_scope(task_id, kind, domain, source)
		VALUES($1,'root_domain','v6x8.com','agent')`, taskID); err != nil {
		t.Fatalf("写基线失败: %v", err)
	}

	scopeOf := func() []string {
		rows, err := d.DB.Query(`SELECT kind||':'||COALESCE(domain,'')||COALESCE(net::text,'')
			FROM task_scope WHERE task_id=$1 ORDER BY id`, taskID)
		if err != nil {
			t.Fatalf("读范围失败: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}

	// 1. 页面里的第三方资源 —— 事故里真实混进去的那些，必须一条都进不来
	for _, c := range []struct{ typ, domain, rawURL string }{
		{"endpoint", "", "https://play.min.io/embed.js"},
		{"endpoint", "", "https://cdn.jsdelivr.net/npm/vue@3/dist/vue.js"},
		{"endpoint", "", "https://winners.club/track.gif"},
		{"endpoint", "", "https://www.google-analytics.com/g/collect"},
		{"subdomain", "evil.example.net", ""},
	} {
		if err := as.AddAutoScope(taskID, c.typ, c.domain, c.rawURL, ""); err != nil {
			t.Fatalf("AddAutoScope 报错: %v", err)
		}
	}
	if got := scopeOf(); len(got) != 1 {
		t.Fatalf("第三方资源被写进了范围，事故复现: %v", got)
	}

	// 2. 目标自己的子域 —— 必须能进
	if err := as.AddAutoScope(taskID, "subdomain", "api.v6x8.com", "", ""); err != nil {
		t.Fatalf("AddAutoScope 报错: %v", err)
	}
	got := scopeOf()
	found := false
	for _, s := range got {
		if s == "subdomain:api.v6x8.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("目标子域没有进范围: %v", got)
	}
	t.Logf("最终范围: %v", got)
}

// TestAddAutoScopeFailsClosedWithoutBaseline 钉住：没有基线的任务不再
// 无条件放行（607/614/616 就是这种形态）。
func TestAddAutoScopeFailsClosedWithoutBaseline(t *testing.T) {
	dsn := os.Getenv("ARTEX_TEST_DSN")
	if dsn == "" {
		dsn = os.Getenv("ARTEX_PG_DSN")
	}
	if dsn == "" {
		t.Skip("无 DSN，跳过")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("连库失败: %v", err)
	}
	defer d.DB.Close()
	as := d.Assets()

	const taskID = int64(970102)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	if err := as.AddAutoScope(taskID, "subdomain", "whatever.com", "", ""); err != nil {
		t.Fatalf("AddAutoScope 报错: %v", err)
	}
	var n int
	d.DB.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, taskID).Scan(&n)
	if n != 0 {
		t.Fatalf("无基线任务仍然自动入范围 %d 条 —— fail-closed 没生效", n)
	}
}
