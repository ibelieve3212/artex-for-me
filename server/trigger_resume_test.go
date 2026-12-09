package server

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 触发队列落库 / 续跑的边界测试。
//
// 这一组真的连库：续跑的判断全在 SQL 的状态机上（哪些算「未完成」、封账封成
// 什么、running 该不该保留），而这些恰恰是最容易写错的地方：
//   - state 写成 stopped/exhausted 那种不存在的值 → WHERE 永远不命中，活永远不续跑
//   - FinishTriggerRun 把 running 也封成 done       → 被打断的活被当成做完了，静默丢活
//   - 合并触发丢掉 runIDs                          → 合并那几条永远停在 pending，反复续跑
// 所以不能只测纯函数。

func newTriggerManager(t *testing.T) *Manager {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.EnsureTriggerRunsTable(); err != nil {
		pg.Close()
		t.Fatal(err)
	}
	m := &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}}
	t.Cleanup(func() {
		// 只删本组造的探针行，不动别人（共享库）。
		_, _ = pg.Exec(`DELETE FROM trigger_runs WHERE agent_key LIKE 'trigtest-%'`)
		pg.Close()
	})
	return m
}

func enqueueProbe(t *testing.T, m *Manager, agent string) int64 {
	t.Helper()
	id, err := m.pg.EnqueueTriggerRun(&db.TriggerRun{
		AgentKey: agent, Title: "t", Message: "m", TaskID: 0, Mergeable: false,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if id <= 0 {
		t.Fatal("enqueue 应返回正数 id")
	}
	return id
}

// makeConv 造一条会话。StartTriggerRun 会把 conversation_id 写进 trigger_runs，
// 那里有外键约束，所以测试不能拿 0 顶。
func makeConv(t *testing.T, m *Manager) int64 {
	t.Helper()
	var id int64
	if err := m.pg.QueryRow(`INSERT INTO conversations (agent_key) VALUES ('trigtest-agent') RETURNING id`).
		Scan(&id); err != nil {
		t.Fatalf("造 conversations: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, id) })
	return id
}

func stateOf(t *testing.T, m *Manager, id int64) string {
	t.Helper()
	var s string
	if err := m.pg.QueryRow(`SELECT state FROM trigger_runs WHERE id=$1`, id).Scan(&s); err != nil {
		t.Fatalf("读 state: %v", err)
	}
	return s
}

// 新建的行必须是 pending，并且出现在「未完成」列表里 —— 这是续跑的全部前提。
func TestTriggerRunEnqueueIsUnfinished(t *testing.T) {
	m := newTriggerManager(t)
	id := enqueueProbe(t, m, "trigtest-enqueue")

	if got := stateOf(t, m, id); got != "pending" {
		t.Fatalf("新建行 state 应为 pending，实际 %q", got)
	}
	rows, err := m.pg.UnfinishedTriggerRuns()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.ID == id {
			found = true
			if r.State != "pending" {
				t.Fatalf("返回的 state 应回填，实际 %q", r.State)
			}
		}
	}
	if !found {
		t.Fatalf("刚入队的行应出现在 UnfinishedTriggerRuns 里（共返回 %d 行）", len(rows))
	}
}

// Start → Finish(done) 之后必须从「未完成」里消失。
// 这条防的是「封账没生效」：不生效的话每次重启都会把同一条活再跑一遍。
func TestTriggerRunFinishDoneLeavesUnfinished(t *testing.T) {
	m := newTriggerManager(t)
	id := enqueueProbe(t, m, "trigtest-done")

	if err := m.pg.StartTriggerRun(id, makeConv(t, m)); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, m, id); got != "running" {
		t.Fatalf("StartTriggerRun 后 state 应为 running，实际 %q", got)
	}
	if err := m.pg.FinishTriggerRun(id, "done", ""); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, m, id); got != "done" {
		t.Fatalf("收尾后 state 应为 done，实际 %q", got)
	}
	rows, err := m.pg.UnfinishedTriggerRuns()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			t.Fatal("已封 done 的行不该再出现在 UnfinishedTriggerRuns 里")
		}
	}
}

// 关键边界：FinishTriggerRun(id, "running") 必须什么都不写。
//
// 服务正在关 / 手动停时，会话终态是 stopped，调用方会把 "running" 传下来。
// 如果这里也封账（比如误封成 failed 或 done），被打断的活就被判死了：
//   - 封 done   → 活没做完却再也不会续跑，静默丢活
//   - 封 failed → 上面那行走了 failed 分支，同样不再重试
//
// 只有保持 running，下次启动才会被捡回来。
func TestTriggerRunFinishRunningKeepsRow(t *testing.T) {
	m := newTriggerManager(t)
	id := enqueueProbe(t, m, "trigtest-keep")

	if err := m.pg.StartTriggerRun(id, makeConv(t, m)); err != nil {
		t.Fatal(err)
	}
	var attemptsBefore int
	if err := m.pg.QueryRow(`SELECT attempts FROM trigger_runs WHERE id=$1`, id).Scan(&attemptsBefore); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.FinishTriggerRun(id, "running", "服务正在关闭"); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, m, id); got != "running" {
		t.Fatalf("传 running 时不该封账，state 应仍为 running，实际 %q", got)
	}
	var finishedAt *string
	if err := m.pg.QueryRow(`SELECT finished_at::text FROM trigger_runs WHERE id=$1`, id).Scan(&finishedAt); err != nil {
		t.Fatal(err)
	}
	if finishedAt != nil {
		t.Fatalf("传 running 时不该写 finished_at，实际 %q", *finishedAt)
	}
	// 而且必须还在未完成列表里，下次启动才能捡回来。
	rows, err := m.pg.UnfinishedTriggerRuns()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("保持 running 的行必须出现在 UnfinishedTriggerRuns 里，否则重启后不会续跑")
	}
}

// AbandonTriggerRun 用于超过重试上限的残留：必须封成 failed 且写明原因。
func TestTriggerRunAbandonMarksFailed(t *testing.T) {
	m := newTriggerManager(t)
	id := enqueueProbe(t, m, "trigtest-abandon")

	if err := m.pg.AbandonTriggerRun(id, "连续 3 次被中断，已放弃自动续跑"); err != nil {
		t.Fatal(err)
	}
	var state, reason string
	if err := m.pg.QueryRow(`SELECT state, last_error FROM trigger_runs WHERE id=$1`, id).
		Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("放弃后 state 应为 failed，实际 %q", state)
	}
	if reason == "" {
		t.Fatal("放弃后必须写明原因，否则运维看不出为什么这条活不跑了")
	}
}

// 复测的孤儿兜底：只封「没有会话可续」的行，带会话的留给 resumeFindingChecks。
//
// 这条防的是老行为回潮 —— 早先的 RecoverFindingRetests 把所有 pending/running
// 一律封成 stopped 并提示「请重新发起」，等于把手里的活直接扔掉。
func TestRecoverFindingRetestsSealsOnlyOrphans(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	// 造一条 finding（复测有外键）。findings 表用的是 name 不是 title。
	var findingID int64
	if err := pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-retest', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败（schema 差异）: %v", err)
	}
	defer func() { _, _ = pg.Exec(`DELETE FROM finding_retests WHERE finding_id=$1`, findingID) }()
	defer func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) }()

	var convID int64
	if err := pg.QueryRow(`INSERT INTO conversations (agent_key) VALUES ('trigtest-retest-conv') RETURNING id`).
		Scan(&convID); err != nil {
		t.Skipf("造 conversations 失败: %v", err)
	}
	defer func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, convID) }()

	// 同一个 finding 只能有一条活跃复测（idx_finding_retests_active 唯一索引），
	// 所以用两条 finding 各放一条 retest。
	//
	//   orphanID → 无会话，该被兜底封成 stopped
	//   liveID   → 带会话，一个字节都不能动，留给 resumeFindingChecks 续跑
	insertRetest := func(conv *int64) int64 {
		t.Helper()
		var id int64
		var err error
		if conv == nil {
			err = pg.QueryRow(`INSERT INTO finding_retests (finding_id, status, conversation_id, snapshot)
				VALUES ($1, 'running', NULL, '{}'::jsonb) RETURNING id`, findingID).Scan(&id)
		} else {
			err = pg.QueryRow(`INSERT INTO finding_retests (finding_id, status, conversation_id, snapshot)
				VALUES ($1, 'running', $2, '{}'::jsonb) RETURNING id`, findingID, *conv).Scan(&id)
		}
		if err != nil {
			t.Skipf("造 retest 失败: %v", err)
		}
		return id
	}
	orphanID := insertRetest(nil)
	if err := pg.RecoverFindingRetests(); err != nil {
		t.Fatal(err)
	}
	var orphanStatus string
	if err := pg.QueryRow(`SELECT status FROM finding_retests WHERE id=$1`, orphanID).Scan(&orphanStatus); err != nil {
		t.Fatal(err)
	}
	if orphanStatus != "stopped" {
		t.Fatalf("无会话的孤儿复测应被封为 stopped，实际 %q", orphanStatus)
	}

	// 清掉孤儿再验带会话那条（唯一索引不允许两条活跃复测并存）。
	if _, err := pg.Exec(`UPDATE finding_retests SET status='completed' WHERE id=$1`, orphanID); err != nil {
		t.Fatal(err)
	}
	liveID := insertRetest(&convID)
	if err := pg.RecoverFindingRetests(); err != nil {
		t.Fatal(err)
	}
	var liveStatus string
	if err := pg.QueryRow(`SELECT status FROM finding_retests WHERE id=$1`, liveID).Scan(&liveStatus); err != nil {
		t.Fatal(err)
	}
	if liveStatus != "running" {
		t.Fatalf("带会话的复测不该被孤儿兜底碰，state 应仍为 running，实际 %q", liveStatus)
	}
}
