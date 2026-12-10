package server

import (
	"context"
	"strings"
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

// makeConvFor 造一条指定 agent_key 的会话（验证/复测分支靠 agent_key 分流）。
func makeConvFor(t *testing.T, m *Manager, agentKey string) int64 {
	t.Helper()
	var id int64
	if err := m.pg.QueryRow(`INSERT INTO conversations (agent_key) VALUES ($1) RETURNING id`,
		agentKey).Scan(&id); err != nil {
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

// 续跑「已经开跑过」的行（status=running）也必须封账。
//
// 这是移植时抄错的一处，症状极隐蔽：
// runConversationTurn 里原来只在 status=="pending" 时装封账 defer。而
// UnfinishedFindingChecks / UnfinishedFindingRetests 返回的是 pending **和**
// running —— 被 SIGTERM 砍断的那一轮，行早就被 StartFindingCheck 标成 running
// 了。于是续跑时：对话真的跑了一轮（活动条数会增加），但 defer 没装，
// 行永远停在 running。
//
// 后果是双重的：
//
//	· 该 finding 的下一次验证被活跃占用索引挡住（永远轮不到）；
//	· 每次重启都会把它当成未完成再续跑一遍，反复烧 token，日志还显示「续跑 1 条」。
//
// 这里不需要真 LLM：没有可用 ChatAgent 时 runConversationTurn 会在
// resolveChatAgent 处返回，而封账 defer 在此之前就装好了 —— 正好走到这条路径。
func TestRunningCheckGetsSealedByResume(t *testing.T) {
	m := newTriggerManager(t)

	var findingID int64
	if err := m.pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-seal-finding', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_checks WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })

	conv := makeConvFor(t, m, db.FindingVerifierAgentKey)
	var checkID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_checks (finding_id, conversation_id, status, snapshot)
		VALUES ($1, $2, 'running', '{}'::jsonb) RETURNING id`, findingID, conv).Scan(&checkID); err != nil {
		t.Fatalf("造 running check 失败: %v", err)
	}

	s := &Server{m: m, ctx: context.Background(),
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	c, err := m.pg.GetConversation(conv)
	if err != nil || c == nil {
		t.Fatalf("读会话: %v", err)
	}
	// 跑一轮（会在 LLM 不可用处提前返回，封账 defer 已生效）。
	s.runConversationSync(c, "【续跑】把这次验证做完", s.convBusyKey(conv))

	var status, finishedAt, errText string
	if err := m.pg.QueryRow(`SELECT status, coalesce(finished_at::text,''), coalesce(error,'')
		FROM finding_checks WHERE id=$1`, checkID).Scan(&status, &finishedAt, &errText); err != nil {
		t.Fatal(err)
	}
	if status == "running" || status == "pending" {
		t.Fatalf("续跑 running 的行之后必须封账，实际仍是 %q —— 行会永远挂着，"+
			"挡着同一 finding 的下一次验证，且每次重启都被重复续跑", status)
	}
	if finishedAt == "" {
		t.Fatalf("封账必须写 finished_at，实际为空（status=%s）", status)
	}
	if strings.Contains(errText, "服务重启") {
		t.Fatalf("不该用「服务重启…已中断」把活扔掉，实际 error=%q", errText)
	}
}

// 续跑没拉起来时必须退回计数：否则「会话忙」这种一次都没跑的情况也会记进 3 次
// 预算，几次启动空转后这条验证被封成 failed，挡死同一 finding 的后续验证。
func TestResumeAttemptRollback(t *testing.T) {
	m := newTriggerManager(t)

	var findingID int64
	if err := m.pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-rollback', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_checks WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_retests WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })

	var checkID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_checks (finding_id, status, snapshot)
		VALUES ($1, 'pending', '{}'::jsonb) RETURNING id`, findingID).Scan(&checkID); err != nil {
		t.Fatalf("造 check: %v", err)
	}
	if n, err := m.pg.BumpCheckResumeAttempt(checkID); err != nil || n != 1 {
		t.Fatalf("计次应为 1，实际 n=%d err=%v", n, err)
	}
	if err := m.pg.RollbackCheckResumeAttempt(checkID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := m.pg.QueryRow(`SELECT resume_attempts FROM finding_checks WHERE id=$1`, checkID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("退回后应为 0，实际 %d", n)
	}
	// 多退一次不能变成负数（并发/重复调用时会出现）。
	if err := m.pg.RollbackCheckResumeAttempt(checkID); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.QueryRow(`SELECT resume_attempts FROM finding_checks WHERE id=$1`, checkID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("计数不能退成负数，实际 %d", n)
	}

	var retestID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_retests (finding_id, status, snapshot)
		VALUES ($1, 'pending', '{}'::jsonb) RETURNING id`, findingID).Scan(&retestID); err != nil {
		t.Fatalf("造 retest: %v", err)
	}
	if n, err := m.pg.BumpRetestResumeAttempt(retestID); err != nil || n != 1 {
		t.Fatalf("复测计次应为 1，实际 n=%d err=%v", n, err)
	}
	if err := m.pg.RollbackRetestResumeAttempt(retestID); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.QueryRow(`SELECT resume_attempts FROM finding_retests WHERE id=$1`, retestID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("复测退回后应为 0，实际 %d", n)
	}
}

// 同理：复测的 running 行续跑后也必须封账。
func TestRunningRetestGetsSealedByResume(t *testing.T) {
	m := newTriggerManager(t)

	var findingID int64
	if err := m.pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-seal-retest', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_retests WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })

	conv := makeConvFor(t, m, db.FindingRetestAgentKey)
	var retestID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_retests (finding_id, conversation_id, status, snapshot)
		VALUES ($1, $2, 'running', '{}'::jsonb) RETURNING id`, findingID, conv).Scan(&retestID); err != nil {
		t.Fatalf("造 running retest 失败: %v", err)
	}

	s := &Server{m: m, ctx: context.Background(),
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	c, err := m.pg.GetConversation(conv)
	if err != nil || c == nil {
		t.Fatalf("读会话: %v", err)
	}
	s.runConversationSync(c, "【续跑】把这次复测做完", s.convBusyKey(conv))

	var status, finishedAt string
	if err := m.pg.QueryRow(`SELECT status, coalesce(finished_at::text,'')
		FROM finding_retests WHERE id=$1`, retestID).Scan(&status, &finishedAt); err != nil {
		t.Fatal(err)
	}
	if status == "running" || status == "pending" {
		t.Fatalf("续跑 running 的复测之后必须封账，实际仍是 %q", status)
	}
	if finishedAt == "" {
		t.Fatalf("封账必须写 finished_at，实际为空（status=%s）", status)
	}
}
