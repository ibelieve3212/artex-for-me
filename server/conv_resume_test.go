package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ---------------------------------------------------------------------------
// 「被重启砍断的会话」的检测与续跑
//
// 老问题的根子：跑没跑完只存在内存里（s.chatBusy），进程一被砍这个信息就没了。
// 触发式专家靠 trigger_runs / finding_checks 的行状态兜住了，普通对话没有那样
// 一张表 —— 用户发一条消息、容器正好重启，这条对话就成了永久孤儿：会话停在
// 半句上，重启多少次都不会再有下文。
//
// 现在用 conversations.turn_started_at 把这个状态持久化。下面钉三件事：
//   1. 标记能落、能清、能数清楚被打断了几次；
//   2. 启动扫描只捡该捡的（不碰已被触发/验证续跑接管的）；
//   3. 上限到点就放弃，不再每次启动都烧 token。
// ---------------------------------------------------------------------------

func convCounterpart(t *testing.T, m *Manager, agentKey string) int64 {
	t.Helper()
	var id int64
	if err := m.pg.QueryRow(`INSERT INTO conversations (agent_key) VALUES ($1) RETURNING id`,
		agentKey).Scan(&id); err != nil {
		t.Fatalf("造 conversations: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, id) })
	return id
}

func addUserActivity(t *testing.T, m *Manager, convID int64, detail string) {
	t.Helper()
	if _, err := m.pg.Exec(`INSERT INTO conversation_activities (conversation_id, worker, kind, summary, detail)
		VALUES ($1, 'user', 'user', $2, $3)`, convID, detail, detail); err != nil {
		t.Fatalf("造 user 活动: %v", err)
	}
}

func turnMarker(t *testing.T, m *Manager, convID int64) (started string, attempts int) {
	t.Helper()
	if err := m.pg.QueryRow(`SELECT coalesce(turn_started_at::text,''), turn_attempts
		FROM conversations WHERE id=$1`, convID).Scan(&started, &attempts); err != nil {
		t.Fatal(err)
	}
	return started, attempts
}

// 标记的整个生命周期：开跑 → 被砍（标记残留）→ 被扫到 → 清掉；跑完则计数归零。
func TestConversationTurnMarkerLifecycle(t *testing.T) {
	m := newTriggerManager(t)
	conv := convCounterpart(t, m, "trigtest-marker")
	addUserActivity(t, m, conv, "把这件事做完")

	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}
	started, attempts := turnMarker(t, m, conv)
	if started == "" {
		t.Fatal("开跑后 turn_started_at 必须非空 —— 它是进程被砍时唯一的证据")
	}
	if attempts != 0 {
		t.Fatalf("刚开跑时打断计数应为 0，实际 %d", attempts)
	}

	rows, err := m.pg.InterruptedConversationTurns()
	if err != nil {
		t.Fatal(err)
	}
	var found *db.InterruptedTurn
	for i := range rows {
		if rows[i].ConvID == conv {
			found = &rows[i]
		}
	}
	if found == nil {
		t.Fatal("标记非空的会话必须被 InterruptedConversationTurns 扫到")
	}
	if found.Msg != "把这件事做完" {
		t.Fatalf("续跑要带上那一轮的用户输入，期望 %q，实际 %q", "把这件事做完", found.Msg)
	}

	// 续跑前计次（进程若再次被砍，defer 没机会跑，靠这次数字往上走）。
	if err := m.pg.BumpConversationTurnAttempt(conv); err != nil {
		t.Fatal(err)
	}
	// 这一轮又失败了：只清标记，计数留着。
	if err := m.pg.FinishConversationTurn(conv, false); err != nil {
		t.Fatal(err)
	}
	started, attempts = turnMarker(t, m, conv)
	if started != "" {
		t.Fatalf("收尾后标记必须清空，实际残留 %q", started)
	}
	if attempts != 1 {
		t.Fatalf("失败收尾不该再加一次计数（那会把一次中断算成两次），期望 1，实际 %d", attempts)
	}

	// 再被打断一次，然后这一轮真跑完了：计数必须归零（上限针对的是「连续」）。
	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.FinishConversationTurn(conv, true); err != nil {
		t.Fatal(err)
	}
	_, attempts = turnMarker(t, m, conv)
	if attempts != 0 {
		t.Fatalf("正常跑完一次必须把打断计数清零，实际 %d", attempts)
	}
}

// 启动扫描必须真的把会话拉起来，并且拉起来之后把标记清掉（否则每次启动都重跑）。
func TestResumeInterruptedConversationRuns(t *testing.T) {
	m := newTriggerManager(t)
	conv := convCounterpart(t, m, db.FindingVerifierAgentKey)
	addUserActivity(t, m, conv, "把这次检查做完")
	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}

	s := newBareServer(m)
	s.resumeInterruptedConversations()

	// 无 LLM 也得把这一轮跑完并封口 —— 不能留下假标记。
	waitTurnClosed(t, m, conv)
	started, attempts := turnMarker(t, m, conv)
	if started != "" {
		t.Fatalf("续跑跑完后标记必须清空，实际残留 %q", started)
	}
	if attempts != 1 {
		t.Fatalf("拉起前应记一次续跑尝试，期望 1，实际 %d", attempts)
	}
}

// 已被触发队列 / 验证续跑接管的会话不能被通用续跑再拉一次 —— 那是同一轮跑两遍。
func TestResumeSkipsClaimedConversations(t *testing.T) {
	m := newTriggerManager(t)
	conv := convCounterpart(t, m, "trigtest-claimed")
	addUserActivity(t, m, conv, "这条活别处已经在管")
	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}
	// 一条未完成触发行指向这个会话 = 触发续跑会接管它。
	var runID int64
	if err := m.pg.QueryRow(`INSERT INTO trigger_runs
		(agent_key, title, message, state, conversation_id, attempts)
		VALUES ('trigtest-claimed', 't', 'm', 'running', $1, 1) RETURNING id`, conv).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM trigger_runs WHERE id=$1`, runID) })

	s := newBareServer(m)
	s.resumeInterruptedConversations()

	// 等一小会：万一错拉起了，那一轮（无 LLM）会很快跑完并清标记 ——
	// 立刻检查的话可能抢在 goroutine 之前，等于靠时序运气通过。
	time.Sleep(500 * time.Millisecond)

	// 会话没被拉起：标记原样留着（交给触发续跑），计数也不该动。
	started, attempts := turnMarker(t, m, conv)
	if attempts != 0 {
		t.Fatalf("被跳过的会话不该计次（计次 = 被拉起过），实际 %d", attempts)
	}
	if started == "" {
		t.Fatal("被触发行接管的会话不该被通用续跑清标记 —— 那等于把它从触发续跑手里抢走")
	}
	if s.isBusyForTest(conv) {
		t.Fatal("被跳过的会话不该被拉起")
	}
}

// 超过上限就放手：清标记但不拉起、不再计次、并在日志里点名。
func TestResumeAbandonsAfterMaxAttempts(t *testing.T) {
	m := newTriggerManager(t)
	conv := convCounterpart(t, m, "trigtest-abandon")
	addUserActivity(t, m, conv, "这条活每次跑都把进程拖死")
	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`UPDATE conversations SET turn_attempts=$2 WHERE id=$1`,
		conv, convResumeMaxAttempts); err != nil {
		t.Fatal(err)
	}

	s := newBareServer(m)
	s.resumeInterruptedConversations()

	started, attempts := turnMarker(t, m, conv)
	if started != "" {
		t.Fatalf("放弃后续跑不该留下标记（否则每次启动都扫到它），实际 %q", started)
	}
	if attempts != convResumeMaxAttempts {
		t.Fatalf("放弃时不该继续加计数，期望 %d，实际 %d", convResumeMaxAttempts, attempts)
	}
	if s.isBusyForTest(conv) {
		t.Fatal("到上限的会话不该再被拉起")
	}
}

// 带附件的消息 Detail 是 JSON，不能把整坨 JSON 当提示词喂回去。
func TestUserMessageTextUnwrapsAttachments(t *testing.T) {
	if got := userMessageText(`{"text":"看这个文件","attachments":[{"path":"a.txt"}]}`); got != "看这个文件" {
		t.Fatalf("带附件的消息应取 text 字段，实际 %q", got)
	}
	if got := userMessageText("普通消息"); got != "普通消息" {
		t.Fatalf("纯文本应原样返回，实际 %q", got)
	}
	if got := userMessageText("   "); got != "" {
		t.Fatalf("空白应视为空，实际 %q", got)
	}
	// 畸形 JSON 不能吞掉内容：退回原文总比续跑一个空提示词强。
	if got := userMessageText(`{"text":`); got != `{"text":` {
		t.Fatalf("解析失败应退回原文，实际 %q", got)
	}
}

// 只重试「上游/网络」这一类；参数错、密钥错、用户主动停都要立刻返回。
func TestIsTransientChatErr(t *testing.T) {
	yes := []string{
		"Post \"https://api.x/v1/chat\": dial tcp: i/o timeout",
		"read: connection reset by peer",
		"llm: status 503: service unavailable",
		"llm: status 502: bad gateway",
		"429 too many requests",
		"model overloaded",
		"unexpected EOF",
	}
	for _, s := range yes {
		if !isTransientChatErr(errors.New(s)) {
			t.Fatalf("应判为可重试: %q", s)
		}
	}
	no := []string{
		"llm: status 401: invalid api key",
		"llm: status 400: bad request",
		"context canceled",
		"context deadline exceeded",
		"permission denied",
	}
	for _, s := range no {
		if isTransientChatErr(errors.New(s)) {
			t.Fatalf("不该重试: %q", s)
		}
	}
	if isTransientChatErr(nil) {
		t.Fatal("nil 错误不该判为可重试")
	}
}

// 重试骨架：抖动两次后成功；非传输错误立刻返回；用完次数就放弃。
func TestRunWithTransientRetry(t *testing.T) {
	old := chatRetryBackoff
	chatRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { chatRetryBackoff = old })

	s := &Server{}
	var notes []string
	emit := func(a db.Activity) { notes = append(notes, a.Summary) }

	// ① 抖动一次后成功：调用 2 次，最终 nil，且留下「正在自动重试」的提示。
	calls := 0
	err := s.runWithTransientRetry(context.Background(), "a", time.Minute, emit,
		func(ctx context.Context, budget time.Duration) error {
			calls++
			if calls == 1 {
				return errors.New("read: connection reset by peer")
			}
			return nil
		})
	if err != nil {
		t.Fatalf("重试后应当成功，实际 %v", err)
	}
	if calls != 2 {
		t.Fatalf("应调用 2 次（1 次失败 + 1 次重试），实际 %d", calls)
	}
	if len(notes) == 0 || !strings.Contains(strings.Join(notes, "|"), "自动重试") {
		t.Fatalf("重试时必须让用户看见，实际活动=%v", notes)
	}

	// ② 不可重试的错误：只调用 1 次就返回。
	calls = 0
	err = s.runWithTransientRetry(context.Background(), "a", time.Minute, emit,
		func(ctx context.Context, budget time.Duration) error {
			calls++
			return errors.New("llm: status 401: invalid api key")
		})
	if err == nil || calls != 1 {
		t.Fatalf("401 应立刻返回且只调用 1 次，实际 calls=%d err=%v", calls, err)
	}

	// ③ 一直抖动：用满次数后放弃（1 + 2 次重试）。
	calls = 0
	err = s.runWithTransientRetry(context.Background(), "a", time.Minute, emit,
		func(ctx context.Context, budget time.Duration) error {
			calls++
			return errors.New("llm: status 503: service unavailable")
		})
	if err == nil {
		t.Fatal("一直失败必须返回错误，不能假装成功")
	}
	if want := 1 + chatTransientRetries; calls != want {
		t.Fatalf("应调用 %d 次（首次 + %d 次重试），实际 %d", want, chatTransientRetries, calls)
	}
}

// 用户手动停（ctx 取消）时不该继续重试：那不是故障，重试等于无视用户的操作。
func TestRunWithTransientRetryStopsOnCancel(t *testing.T) {
	old := chatRetryBackoff
	chatRetryBackoff = []time.Duration{time.Second}
	t.Cleanup(func() { chatRetryBackoff = old })

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := (&Server{}).runWithTransientRetry(ctx, "a", time.Minute, func(db.Activity) {},
		func(c context.Context, budget time.Duration) error {
			calls++
			cancel() // 用户在跑的过程中按了停止
			return errors.New("read: connection reset by peer")
		})
	if err == nil {
		t.Fatal("被取消时应返回错误")
	}
	if calls != 1 {
		t.Fatalf("用户停掉之后不该再重试，实际调用 %d 次", calls)
	}
}

// ---------------------------------------------------------------------------

// newBareServer 造一个只够跑续跑逻辑的 Server：没有 LLM，所以
// runConversationTurn 会在 resolveChatAgent 处收尾 —— 正好覆盖「封口」这一步。
func newBareServer(m *Manager) *Server {
	return &Server{m: m, ctx: context.Background(),
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
}

func (s *Server) isBusyForTest(convID int64) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	return s.chatBusy[s.convBusyKey(convID)]
}

// waitTurnClosed 等续跑的那一轮跑完并封口（无 LLM 时很快）。
func waitTurnClosed(t *testing.T, m *Manager, convID int64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var started string
		if err := m.pg.QueryRow(`SELECT coalesce(turn_started_at::text,'') FROM conversations
			WHERE id=$1`, convID).Scan(&started); err == nil && started == "" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("会话 %d 的标记一直没被清掉 —— 续跑没跑完（等于没恢复）", convID)
}

// 关键判据：标记非空但最后一条活动已经是工具结果/助手的半句话 ——
// 这种「跑到一半、已有产出」的轮次，靠「最后一条是 user」是扫不到的。
// 用标记才能扫到；这条测试就是钉住这个差别的。
func TestInterruptedDetectedEvenAfterPartialOutput(t *testing.T) {
	m := newTriggerManager(t)
	conv := convCounterpart(t, m, "trigtest-partial")
	addUserActivity(t, m, conv, "把这件事做完")
	// 已经产生了内容（工具调用），但这一轮还没跑完 —— 这是最常见的中断形态：
	// 模型调了几轮工具之后容器被重启。靠「最后一条活动是 user」是扫不到它的。
	if _, err := m.pg.Exec(`INSERT INTO conversation_activities (conversation_id, worker, kind, summary, detail)
		VALUES ($1, 'assistant', 'tool_use', 'Bash', '{"command":"ls"}')`, conv); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.MarkConversationTurnStart(conv); err != nil {
		t.Fatal(err)
	}

	s := newBareServer(m)
	s.resumeInterruptedConversations()

	// 走 Server 侧才测得到判据：靠 DB 方法本身是对的，但调用方用错了查询照样漏。
	waitTurnClosed(t, m, conv)
	_, attempts := turnMarker(t, m, conv)
	if attempts != 1 {
		t.Fatalf("已产生部分输出的中断轮次必须被续跑（计次应为 1，实际 %d）—— "+
			"只认「最后一条是 user」会漏掉这种形态", attempts)
	}
}

// 连续被打断两次时不能套娃：【续跑】…【续跑】…【续跑】…
// 上一轮存的本身就是续跑提示，续跑时必须剥壳取回原始输入再重新包一次。
func TestConvResumeMessageDoesNotNest(t *testing.T) {
	orig := "把这件事做完"
	once := convResumeMessage(orig)
	// 剥壳：从一次续跑提示里取回原始输入。
	if got := userMessageText(once); got != orig {
		t.Fatalf("应剥掉续跑壳取回原始输入，期望 %q，实际 %q", orig, got)
	}
	// 再包一次仍然是「一层壳 + 原始输入」，不该出现两个分隔线。
	twice := convResumeMessage(userMessageText(once))
	if strings.Count(twice, convResumeDivider) != 1 {
		t.Fatalf("续跑提示只能有一层壳，实际出现 %d 个分隔线", strings.Count(twice, convResumeDivider))
	}
	if !strings.HasSuffix(twice, orig) {
		t.Fatalf("剥壳后重新包，原始输入必须原样在末尾，实际 %q", twice)
	}
}

// 重试时，失败那次尝试的终态活动必须被丢掉 —— 否则同一个会话里会留下
// 「终态 model_error」和「终态 completed」两个互相矛盾的结局。
// 这正是端到端里看到的形态：result(model_error) → 重试 → result(completed)。
func TestRetryDropsAbandonedAttemptsTerminal(t *testing.T) {
	old := chatRetryBackoff
	chatRetryBackoff = []time.Duration{time.Millisecond}
	t.Cleanup(func() { chatRetryBackoff = old })

	var got []string
	emit := func(a db.Activity) { got = append(got, a.Kind+"|"+a.Summary) }

	calls := 0
	err := (&Server{}).runWithTransientRetryE(context.Background(), "a", time.Minute, emit,
		func(ctx context.Context, budget time.Duration, emitNow func(db.Activity)) error {
			calls++
			if calls == 1 {
				// 失败那一轮自己落的终态：不该出现在最终记录里。
				emitNow(db.Activity{Kind: "result", Summary: "终态 model_error：重试用尽"})
				return errors.New("llm: status 503: service unavailable")
			}
			emitNow(db.Activity{Kind: "result", Summary: "终态 completed：做完了"})
			return nil
		})
	if err != nil {
		t.Fatalf("重试后应成功，实际 %v", err)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "model_error") {
		t.Fatalf("作废那次的终态不该落库，实际收到:\n%s", joined)
	}
	if !strings.Contains(joined, "completed") {
		t.Fatalf("成功那次的终态必须保留，实际收到:\n%s", joined)
	}
	// 顺序：重试提示要在成功终态之前。
	iNote := strings.Index(joined, "自动重试")
	iDone := strings.Index(joined, "completed")
	if iNote < 0 || iDone < 0 || iNote > iDone {
		t.Fatalf("「正在自动重试」应出现在成功终态之前，实际:\n%s", joined)
	}

	// 反过来：真的放弃时，最后一次的终态必须补上（否则用户看不到任何终态）。
	calls = 0
	got = nil
	err = (&Server{}).runWithTransientRetryE(context.Background(), "a", time.Minute, emit,
		func(ctx context.Context, budget time.Duration, emitNow func(db.Activity)) error {
			calls++
			emitNow(db.Activity{Kind: "result", Summary: "终态 model_error：重试用尽"})
			return errors.New("llm: status 503: service unavailable")
		})
	if err == nil {
		t.Fatal("一直失败必须返回错误")
	}
	if !strings.Contains(strings.Join(got, "\n"), "model_error") {
		t.Fatalf("彻底放弃时终态必须补上，实际收到: %v", got)
	}
}

// 验证/复测的续跑也要有上限：一条「每次跑都把进程拖死」的验证不能永远被捞。
//
// 没有上限时它会一直在启动时被拉起：永远得不出结论，且一直占着
// idx_finding_checks_active 挡死该 finding 之后的所有验证。
func TestResumeFindingChecksGivesUpAfterMaxAttempts(t *testing.T) {
	m := newTriggerManager(t)

	var findingID int64
	if err := m.pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-checkcap', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_checks WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })

	conv := convCounterpart(t, m, db.FindingVerifierAgentKey)
	var checkID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_checks
		(finding_id, conversation_id, status, snapshot) VALUES ($1,$2,'running','{}'::jsonb)
		RETURNING id`, findingID, conv).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	// 已经续跑满上限了。
	if _, err := m.pg.Exec(`UPDATE finding_checks SET resume_attempts=$2 WHERE id=$1`,
		checkID, checkResumeMaxAttempts); err != nil {
		t.Fatal(err)
	}

	s := newBareServer(m)
	s.resumeFindingChecks()

	var status, errText string
	if err := m.pg.QueryRow(`SELECT status, coalesce(error,'') FROM finding_checks WHERE id=$1`,
		checkID).Scan(&status, &errText); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("到上限的验证必须封成 failed（否则它一直占着活跃占用索引），实际 %q", status)
	}
	if !strings.Contains(errText, "放弃自动续跑") {
		t.Fatalf("放弃时要说清原因，实际 error=%q", errText)
	}
	// 关键：必须离开活跃状态，该 finding 才能再发起下一次验证。
	var activeRows int
	if err := m.pg.QueryRow(`SELECT count(*) FROM finding_checks
		WHERE finding_id=$1 AND status IN ('pending','running')`, findingID).Scan(&activeRows); err != nil {
		t.Fatalf("查活跃验证: %v", err)
	}
	if activeRows > 0 {
		t.Fatal("放弃后仍占着活跃验证位 —— 该 finding 之后再也发不起验证")
	}
	if s.isBusyForTest(conv) {
		t.Fatal("到上限的验证不该再被拉起")
	}
}

// 没过上限的验证照旧要续跑（别把上限写成「一律放弃」）。
func TestResumeFindingCheckStillRunsBelowCap(t *testing.T) {
	m := newTriggerManager(t)

	var findingID int64
	if err := m.pg.QueryRow(`INSERT INTO findings (name, severity, status)
		VALUES ('trigtest-checkrun', 'low', 'open') RETURNING id`).Scan(&findingID); err != nil {
		t.Skipf("造 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM finding_checks WHERE finding_id=$1`, findingID) })
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })

	conv := convCounterpart(t, m, db.FindingVerifierAgentKey)
	var checkID int64
	if err := m.pg.QueryRow(`INSERT INTO finding_checks
		(finding_id, conversation_id, status, snapshot) VALUES ($1,$2,'running','{}'::jsonb)
		RETURNING id`, findingID, conv).Scan(&checkID); err != nil {
		t.Fatal(err)
	}

	s := newBareServer(m)
	n := s.resumeFindingChecks()
	if n != 1 {
		t.Fatalf("未到上限的验证应被续跑（返回 1），实际 %d", n)
	}
	var attempts int
	if err := m.pg.QueryRow(`SELECT resume_attempts FROM finding_checks WHERE id=$1`,
		checkID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("续跑一次应计一次，实际 %d", attempts)
	}
	waitTurnClosed(t, m, conv)
}
