package db

import (
	"context"
	"errors"
	"testing"
)

// finding_checks 是「上报后反证验证」的落库层。这套用例钉的是状态机与写回语义，
// 不是 SQL 语法——真正容易出错的地方都在状态迁移的边界上：
//   - 一个 finding 同时只能有一个活跃验证（否则并发点两下会跑两遍 LLM）
//   - 结论只能写一次，且只能在 running 期间写
//   - 取消优先于已写入的结论（掐掉的验证不能算完成）
//   - 写回只在 finding 仍为 pending 时生效（重放不能覆盖人工处置）

// insertTestFinding 建一条 pending finding（finding_checks 的外键要求）。
func insertTestFinding(t *testing.T, d *DB, taskID int64) int64 {
	t.Helper()
	var nodeID int64
	if err := d.DB.QueryRow(`INSERT INTO exploration_nodes (exploration_id, kind, payload, state)
		SELECT exploration_id, 'finding', '{"text":"测试漏洞"}', 'confirmed' FROM tasks WHERE id=$1 RETURNING id`, taskID).Scan(&nodeID); err != nil {
		t.Fatalf("建 finding 节点失败: %v", err)
	}
	var id int64
	err := d.DB.QueryRow(`INSERT INTO findings (task_id, node_id, vulnclass, name, severity, summary, evidence, worker)
		VALUES ($1,$2,'sqli','登录处 SQL 注入','high','布尔盲注可复现','payload: 1 and 1=1', 'worker-1') RETURNING id`, taskID, nodeID).Scan(&id)
	if err != nil {
		t.Fatalf("建 finding 失败: %v", err)
	}
	t.Cleanup(func() {
		d.DB.Exec(`DELETE FROM findings WHERE id=$1`, id)
		d.DB.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, nodeID)
	})
	return id
}

func findingStatus(t *testing.T, d *DB, id int64) string {
	t.Helper()
	var st string
	if err := d.DB.QueryRow(`SELECT status FROM findings WHERE id=$1`, id).Scan(&st); err != nil {
		t.Fatalf("读 finding 状态失败: %v", err)
	}
	return st
}

func TestFindingCheckLifecycle(t *testing.T) {
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	c, conv, created, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	if !created || conv == nil || c.Status != "pending" {
		t.Fatalf("新建验证状态不对: created=%v conv=%v status=%s", created, conv != nil, c.Status)
	}
	if conv.AgentKey != FindingVerifierAgentKey {
		t.Fatalf("会话 agent_key=%s，应为 %s", conv.AgentKey, FindingVerifierAgentKey)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })

	// 快照必须冻结在创建那一刻：finding + 资产 + 约束三块都要在。
	var assets, constraints string
	if err := d.DB.QueryRow(`SELECT snapshot->>'assets', snapshot->>'constraints' FROM finding_checks WHERE id=$1`, c.ID).
		Scan(&assets, &constraints); err != nil {
		t.Fatalf("快照缺失: %v", err)
	}
	if assets == "" || constraints == "" {
		t.Fatalf("快照块为空: assets=%q constraints=%q", assets, constraints)
	}

	// 并发重复发起 → 去重返回同一条，不新建会话（点两下不该跑两遍 LLM）。
	c2, conv2, created2, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("重复建验证失败: %v", err)
	}
	if created2 || conv2 != nil || c2.ID != c.ID {
		t.Fatalf("重复发起未去重: created=%v id=%d want %d", created2, c2.ID, c.ID)
	}

	// 未开始就写结论 → 拒绝（status 仍是 pending）。
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "s", "e"); !errors.Is(err, ErrCheckNotRunning) {
		t.Fatalf("pending 时写结论应被拒，得到 %v", err)
	}

	if started, err := d.StartFindingCheck(ctx, c.ID); err != nil || !started {
		t.Fatalf("启动失败: started=%v err=%v", started, err)
	}
	// 二次启动不再生效（幂等，避免重跑覆盖 started_at）。
	if started, _ := d.StartFindingCheck(ctx, c.ID); started {
		t.Fatal("重复启动应返回 false")
	}

	// 非法 verdict / 空证据 → 拒绝。
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "maybe", "s", "e"); err == nil {
		t.Fatal("非法 verdict 应被拒")
	}
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "  ", "e"); err == nil {
		t.Fatal("空 summary 应被拒")
	}

	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "重放确认可复现", "两次请求响应长度差异稳定"); err != nil {
		t.Fatalf("写结论失败: %v", err)
	}
	// 同样内容重试安全（网络抖动重发不该报错）…
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "重放确认可复现", "两次请求响应长度差异稳定"); err != nil {
		t.Fatalf("同内容重试应幂等: %v", err)
	}
	// …但换成另一个结论必须拒绝（一条验证只有一个结论）。
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "false_positive", "改主意", "新证据"); !errors.Is(err, ErrCheckNotRunning) {
		t.Fatalf("改写结论应被拒，得到 %v", err)
	}

	got, err := d.FindingCheckForConversation(ctx, conv.ID)
	if err != nil || got == nil {
		t.Fatalf("按会话读验证失败: %v", err)
	}
	if got.Verdict != "verified" || got.Summary != "重放确认可复现" {
		t.Fatalf("结论未落库: %+v", got)
	}

	// 收场 → verified 写回 findings.status=confirmed。
	if err := d.FinishFindingCheck(c.ID, "completed", ""); err != nil {
		t.Fatalf("收场失败: %v", err)
	}
	if st := findingStatus(t, d, findingID); st != FindingConfirmed {
		t.Fatalf("verified 应写回 confirmed，实际 %s", st)
	}
	// 收场后再写结论 → 拒绝。
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "再写一次", "x"); !errors.Is(err, ErrCheckNotRunning) {
		t.Fatalf("收场后写结论应被拒，得到 %v", err)
	}

	list, err := d.ListFindingChecks(findingID)
	if err != nil || len(list) != 1 {
		t.Fatalf("历史列表不对: n=%d err=%v", len(list), err)
	}
	if list[0].Snapshot != nil {
		t.Fatal("列表不该带 snapshot（体积大且只在 agent 侧读）")
	}
}

func TestFindingCheckFalsePositiveDismissesNode(t *testing.T) {
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	var nodeID int64
	if err := d.DB.QueryRow(`SELECT node_id FROM findings WHERE id=$1`, findingID).Scan(&nodeID); err != nil {
		t.Fatalf("读节点失败: %v", err)
	}

	c, conv, _, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })
	if _, err := d.StartFindingCheck(ctx, c.ID); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "false_positive", "软 404", "对照请求同样返回 200 + 同长度页面"); err != nil {
		t.Fatalf("写结论失败: %v", err)
	}
	if err := d.FinishFindingCheck(c.ID, "completed", ""); err != nil {
		t.Fatalf("收场失败: %v", err)
	}
	if st := findingStatus(t, d, findingID); st != FindingFalsePositive {
		t.Fatalf("误报应写回 false_positive，实际 %s", st)
	}
	// 探索节点要置 dismissed，否则任务图里还挂着一个「已证伪的漏洞」。
	var state string
	var completed bool
	if err := d.DB.QueryRow(`SELECT state, completed_at IS NOT NULL FROM exploration_nodes WHERE id=$1`, nodeID).
		Scan(&state, &completed); err != nil {
		t.Fatalf("读节点状态失败: %v", err)
	}
	if state != "dismissed" || !completed {
		t.Fatalf("节点应为 dismissed 且有 completed_at，实际 state=%s completed=%v", state, completed)
	}
}

func TestFindingCheckInconclusiveKeepsStatus(t *testing.T) {
	// inconclusive 存在的意义：目标不可达 / 缺登录态时，既不能算确认也不能算误报。
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	c, conv, _, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })
	if _, err := d.StartFindingCheck(ctx, c.ID); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "inconclusive", "目标已下线", "三次重放均 connect timeout"); err != nil {
		t.Fatalf("写结论失败: %v", err)
	}
	if err := d.FinishFindingCheck(c.ID, "completed", ""); err != nil {
		t.Fatalf("收场失败: %v", err)
	}
	if st := findingStatus(t, d, findingID); st != FindingPending {
		t.Fatalf("inconclusive 不该改状态，实际 %s", st)
	}
}

func TestFindingCheckCancelBeatsVerdict(t *testing.T) {
	// 模型先存了结论、会话随后被掐断 → 最终状态必须是 stopped，不能算 completed。
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	c, conv, _, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })
	if _, err := d.StartFindingCheck(ctx, c.ID); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "看起来能复现", "一次请求 200"); err != nil {
		t.Fatalf("写结论失败: %v", err)
	}
	if err := d.FinishFindingCheck(c.ID, "stopped", "验证已停止"); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	var status, verdict string
	if err := d.DB.QueryRow(`SELECT status, verdict FROM finding_checks WHERE id=$1`, c.ID).Scan(&status, &verdict); err != nil {
		t.Fatalf("读验证失败: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("取消应封成 stopped，实际 %s", status)
	}
	// 停止的验证不该写回 finding 状态——半截证据不足以下结论。
	if st := findingStatus(t, d, findingID); st != FindingPending {
		t.Fatalf("stopped 不该写回状态，实际 %s", st)
	}
}

func TestFindingCheckCompletedWithoutVerdictFails(t *testing.T) {
	// 会话正常结束但模型没调结果工具 → failed + 可读原因，而不是「completed 但空结论」。
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	c, conv, _, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })
	if _, err := d.StartFindingCheck(ctx, c.ID); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := d.FinishFindingCheck(c.ID, "completed", ""); err != nil {
		t.Fatalf("收场失败: %v", err)
	}
	var status, reason string
	if err := d.DB.QueryRow(`SELECT status, error FROM finding_checks WHERE id=$1`, c.ID).Scan(&status, &reason); err != nil {
		t.Fatalf("读验证失败: %v", err)
	}
	if status != "failed" || reason == "" {
		t.Fatalf("无结论的 completed 应转 failed 并写原因，实际 status=%s reason=%q", status, reason)
	}
}

func TestFindingCheckNoOverwriteManualTriage(t *testing.T) {
	// 人已经把 finding 处置成 ignored，随后一个迟到的 verified 不能把它改回 confirmed。
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	ctx := context.Background()

	c, conv, _, err := d.CreateFindingCheck(ctx, findingID, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })
	if _, err := d.StartFindingCheck(ctx, c.ID); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := d.RecordFindingCheckResult(ctx, conv.ID, "verified", "确认", "证据"); err != nil {
		t.Fatalf("写结论失败: %v", err)
	}
	if _, err := d.DB.Exec(`UPDATE findings SET status=$1 WHERE id=$2`, FindingIgnored, findingID); err != nil {
		t.Fatalf("人工处置失败: %v", err)
	}
	if err := d.FinishFindingCheck(c.ID, "completed", ""); err != nil {
		t.Fatalf("收场失败: %v", err)
	}
	if st := findingStatus(t, d, findingID); st != FindingIgnored {
		t.Fatalf("人工处置被覆盖了：%s", st)
	}
}

func TestRecoverFindingChecksSealsOnlyOrphans(t *testing.T) {
	// 启动兜底只封「没有会话可续」的行；带会话的行交给续跑，不在这里判死。
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	ctx := context.Background()

	withConv := insertTestFinding(t, d, taskID)
	c1, conv, _, err := d.CreateFindingCheck(ctx, withConv, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })

	// 另一条：模拟会话已被删除（外键 SET NULL）→ 孤儿行。
	orphan := insertTestFinding(t, d, taskID)
	c2, conv2, _, err := d.CreateFindingCheck(ctx, orphan, FindingCheckKindVerify)
	if err != nil {
		t.Fatalf("建验证失败: %v", err)
	}
	if _, err := d.DB.Exec(`DELETE FROM conversations WHERE id=$1`, conv2.ID); err != nil {
		t.Fatalf("删会话失败: %v", err)
	}
	// 触发器已把它封成 stopped，手动改回 pending 模拟「进程崩在这中间」。
	if _, err := d.DB.Exec(`UPDATE finding_checks SET status='pending', finished_at=NULL WHERE id=$1`, c2.ID); err != nil {
		t.Fatalf("重置失败: %v", err)
	}

	unfinished, err := d.UnfinishedFindingChecks()
	if err != nil {
		t.Fatalf("读未完成失败: %v", err)
	}
	found := map[int64]bool{}
	for _, c := range unfinished {
		found[c.ID] = true
	}
	if !found[c1.ID] || !found[c2.ID] {
		t.Fatalf("未完成列表不全: %v", found)
	}
}

func TestCreateFindingCheckRejectsBadKind(t *testing.T) {
	d, _ := testStore(t)
	taskID := insertTestTask(t, d)
	findingID := insertTestFinding(t, d, taskID)
	if _, _, _, err := d.CreateFindingCheck(context.Background(), findingID, "scan"); err == nil {
		t.Fatal("非法 kind 应被拒")
	}
}
