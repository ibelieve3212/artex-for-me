package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 任务流量保留期清理的边界测试。
//
// 这一组真的连库：清理器的「哪些任务该清」由 SQL 决定（status + updated_at），
// 而这条 SQL 恰恰是最容易写错的地方 —— 少一个 status 就会删掉正在抓的证据。
// 所以不能只测纯函数。

func newRetentionManager(t *testing.T) *Manager {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM tasks WHERE name LIKE 'retention-test-%'`)
	})
	return m
}

// makeTask 造一条任务并返回 id；ageDays 决定 updated_at 往前推多久。
// tasks.exploration_id 非空且外键指向 explorations，所以先建一条探索。
func makeTask(t *testing.T, m *Manager, name, status string, ageDays int) int64 {
	t.Helper()
	var expID int64
	if err := m.pg.QueryRow(`
		INSERT INTO explorations (goal) VALUES ($1) RETURNING id`,
		"retention-test-exp-"+name).Scan(&expID); err != nil {
		t.Fatalf("造探索失败: %v", err)
	}
	var id int64
	err := m.pg.QueryRow(`
		INSERT INTO tasks (name, description, goal, status, exploration_id, updated_at)
		VALUES ($1, 'retention test', 'retention test', $2, $3, now() - make_interval(days => $4))
		RETURNING id`, "retention-test-"+name, status, expID, ageDays).Scan(&id)
	if err != nil {
		t.Fatalf("造任务失败: %v", err)
	}
	return id
}

// makeTaskDeleted 造一条已软删的任务（deleted_at 非空），updated_at 往前推。
func makeTaskDeleted(t *testing.T, m *Manager, name string, ageDays int) int64 {
	t.Helper()
	var expID int64
	if err := m.pg.QueryRow(`INSERT INTO explorations (goal) VALUES ($1) RETURNING id`,
		"retention-test-exp-"+name).Scan(&expID); err != nil {
		t.Fatalf("造探索失败: %v", err)
	}
	var id int64
	err := m.pg.QueryRow(`
		INSERT INTO tasks (name, description, goal, status, exploration_id, updated_at, deleted_at)
		VALUES ($1, 'retention test', 'retention test', 'done', $2,
		        now() - make_interval(days => $3), now())
		RETURNING id`, "retention-test-"+name, expID, ageDays).Scan(&id)
	if err != nil {
		t.Fatalf("造已删任务失败: %v", err)
	}
	return id
}

// trafficDir 造一个任务流量目录，返回路径。
func trafficDir(t *testing.T, m *Manager, taskID int64) string {
	t.Helper()
	p := filepath.Join(m.dir, "traffic-tasks", itoa64(taskID))
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "traffic.db"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// TestPurgeExpiredTaskTrafficDeletesOnlyFinishedOld：
// 终态（done/failed/timeout）且够老的删掉；运行中、暂停中、太新的一律不动。
func TestPurgeExpiredTaskTrafficDeletesOnlyFinishedOld(t *testing.T) {
	m := newRetentionManager(t)

	oldDone := makeTask(t, m, "old-done", "done", 10)
	oldFailed := makeTask(t, m, "old-failed", "failed", 10)
	oldTimeout := makeTask(t, m, "old-timeout", "timeout", 10)
	freshDone := makeTask(t, m, "fresh-done", "done", 1)
	running := makeTask(t, m, "old-running", "running", 10)
	created := makeTask(t, m, "old-created", "created", 10)
	paused := makeTask(t, m, "old-paused", "paused", 10)

	for _, id := range []int64{oldDone, oldFailed, oldTimeout, freshDone, running, created, paused} {
		trafficDir(t, m, id)
	}

	n, freed, err := m.purgeExpiredTaskTraffic(7)
	if err != nil {
		t.Fatalf("清理报错: %v", err)
	}
	if n != 3 {
		t.Fatalf("应删 3 个（done/failed/timeout 且够老），实际 %d", n)
	}
	if freed <= 0 {
		t.Fatalf("应统计出释放字节数，实际 %d", freed)
	}

	gone := func(id int64) bool {
		_, err := os.Stat(filepath.Join(m.dir, "traffic-tasks", itoa64(id)))
		return os.IsNotExist(err)
	}
	for _, id := range []int64{oldDone, oldFailed, oldTimeout} {
		if !gone(id) {
			t.Errorf("任务 %d 已结束且超期，应被删", id)
		}
	}
	// 这三条是安全边界，任何一条被删都是事故。
	for _, id := range []int64{freshDone, running, created, paused} {
		if gone(id) {
			t.Errorf("任务 %d 不该被删（运行中/太新/暂停中）", id)
		}
	}
}

// TestPurgeExpiredTaskTrafficDisabled 保留期 0 = 功能关闭，一个都不能删。
func TestPurgeExpiredTaskTrafficDisabled(t *testing.T) {
	m := newRetentionManager(t)
	id := makeTask(t, m, "disabled", "done", 100)
	p := trafficDir(t, m, id)

	for _, days := range []int{0, -1} {
		n, _, err := m.purgeExpiredTaskTraffic(days)
		if err != nil {
			t.Fatalf("days=%d 报错: %v", days, err)
		}
		if n != 0 {
			t.Fatalf("days=%d 时应关闭清理，实际删了 %d 个", days, n)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("days=%d 时目录不该被删: %v", days, err)
		}
	}
}

// TestTrafficRetentionDaysSetting 读设置的三个回落分支。
func TestTrafficRetentionDaysSetting(t *testing.T) {
	m := newRetentionManager(t)
	key := settingTrafficRetentionDays
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1`, key) })

	// 未设置 → 默认（关闭）
	_, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1`, key)
	if got := m.trafficRetentionDays(); got != defaultTrafficRetentionDays {
		t.Fatalf("未设置时应回落默认 %d，实际 %d", defaultTrafficRetentionDays, got)
	}

	// 正常值
	if err := m.SetTrafficRetentionDays(7); err != nil {
		t.Fatal(err)
	}
	if got := m.trafficRetentionDays(); got != 7 {
		t.Fatalf("应读到 7，实际 %d", got)
	}

	// 非法值 → 回落默认
	if err := m.pg.SetSetting(key, "abc"); err != nil {
		t.Fatal(err)
	}
	if got := m.trafficRetentionDays(); got != defaultTrafficRetentionDays {
		t.Fatalf("非法值应回落默认，实际 %d", got)
	}

	// 负数经 SetTrafficRetentionDays 被夹成 0
	if err := m.SetTrafficRetentionDays(-5); err != nil {
		t.Fatal(err)
	}
	if got := m.trafficRetentionDays(); got != 0 {
		t.Fatalf("负数应被夹成 0，实际 %d", got)
	}
}

// TestLLMRecordsRetentionDeletesOldRows 只删够老的记录。
func TestLLMRecordsRetentionDeletesOldRows(t *testing.T) {
	m := newRetentionManager(t)
	if err := m.pg.EnsureLLMRecordsTable(); err != nil {
		t.Skipf("llm_records 表不可用: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM llm_records WHERE model='retention-test-model'`)
	})

	for _, age := range []int{40, 1} {
		if _, err := m.pg.Exec(`
			INSERT INTO llm_records (ts, model, status)
			VALUES (now() - make_interval(days => $1), 'retention-test-model', 'ok')`, age); err != nil {
			t.Fatalf("插记录失败: %v", err)
		}
	}

	n, err := m.pg.DeleteLLMRecordsBefore(time.Now().Add(-30 * 24 * time.Hour))
	if err != nil {
		t.Fatalf("清理报错: %v", err)
	}
	if n < 1 {
		t.Fatalf("应至少删掉 1 条 40 天前的记录，实际 %d", n)
	}

	var left int
	if err := m.pg.QueryRow(
		`SELECT COUNT(*) FROM llm_records WHERE model='retention-test-model'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 1 {
		t.Fatalf("应只剩 1 条新记录，实际 %d", left)
	}
}

// 未终态的任务流量绝不能被清 —— 那可能是正在抓的证据。
//
// 这条覆盖 status 白名单的另一半：runing/paused/created 即使 updated_at 很老
// 也必须留着。老 SQL 里写 ('done','stopped','exhausted') 时，running 恰好不在
// 里面所以「碰巧安全」，但一旦有人把白名单改成黑名单（NOT IN (...)）就会误删。
func TestPurgeKeepsNonTerminalTraffic(t *testing.T) {
	m := newRetentionManager(t)
	if m == nil {
		return
	}
	want := map[int64]string{}
	for _, st := range []string{"running", "paused", "created"} {
		id := makeTask(t, m, "keep-"+st, st, 30)
		trafficDir(t, m, id)
		want[id] = st
	}
	n, _, err := m.purgeExpiredTaskTraffic(7)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("未终态任务不该被清，实际清了 %d 个", n)
	}
	for id, st := range want {
		if _, err := os.Stat(filepath.Join(m.dir, "traffic-tasks", itoa64(id))); err != nil {
			t.Fatalf("状态 %s 的任务 #%d 流量目录不该被删: %v", st, id, err)
		}
	}
}

// 已软删的任务不在清理口径里（SQL 是 deleted_at IS NULL）。
// 它们可能已被别处接管/归档，清理器不该再动它的目录。
func TestPurgeSkipsSoftDeletedTask(t *testing.T) {
	m := newRetentionManager(t)
	if m == nil {
		return
	}
	id := makeTaskDeleted(t, m, "softdeleted", 30)
	dir := trafficDir(t, m, id)
	n, _, err := m.purgeExpiredTaskTraffic(7)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("已软删的任务不该被清，实际清了 %d 个", n)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("已软删任务的流量目录不该被删: %v", err)
	}
}

// 第二遍必须什么都不清（幂等）。
//
// 6 小时一次的 ticker 会反复调同一个函数。如果它每次都报「清了 N 个」
// 或每次都重新统计已删目录，运维会以为清理器在无限删东西。
func TestPurgeIsIdempotent(t *testing.T) {
	m := newRetentionManager(t)
	if m == nil {
		return
	}
	id := makeTask(t, m, "idem", "done", 30)
	trafficDir(t, m, id)

	n1, freed1, err := m.purgeExpiredTaskTraffic(7)
	if err != nil {
		t.Fatal(err)
	}
	if n1 != 1 || freed1 <= 0 {
		t.Fatalf("第一遍应清 1 个并报告释放字节，实际 n=%d freed=%d", n1, freed1)
	}
	n2, freed2, err := m.purgeExpiredTaskTraffic(7)
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 0 || freed2 != 0 {
		t.Fatalf("第二遍应什么都不清，实际 n=%d freed=%d", n2, freed2)
	}
}

// tick 间隔必须可覆盖、且不接受过小/非法的值 —— 它存在的意义就是让这条
// 「每 6 小时走一遍」的循环能被真的验证一次。
func TestRetentionTickOverride(t *testing.T) {
	t.Setenv("ARTEX_RETENTION_TICK", "")
	if got := retentionTick(); got != trafficRetentionInterval {
		t.Fatalf("没配环境变量时应用默认间隔 %s，实际 %s", trafficRetentionInterval, got)
	}
	t.Setenv("ARTEX_RETENTION_TICK", "20s")
	if got := retentionTick(); got != 20*time.Second {
		t.Fatalf("应接受 20s，实际 %s", got)
	}
	// 太小 → 回落默认，避免配成 0 变成忙等。
	t.Setenv("ARTEX_RETENTION_TICK", "1s")
	if got := retentionTick(); got != trafficRetentionInterval {
		t.Fatalf("过小应回落默认，实际 %s", got)
	}
	t.Setenv("ARTEX_RETENTION_TICK", "不是时长")
	if got := retentionTick(); got != trafficRetentionInterval {
		t.Fatalf("非法值应回落默认，实际 %s", got)
	}
}
