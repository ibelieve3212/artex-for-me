package db

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) (*DB, *AssetStore) {
	t.Helper()
	dsn := os.Getenv("ARTEX_TEST_DSN")
	if dsn == "" {
		dsn = os.Getenv("ARTEX_PG_DSN")
	}
	if dsn == "" {
		t.Skip("无 DSN，跳过（这些用例验的是落表行为）")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("连库失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Close() })
	return d, d.Assets()
}

// TestUpsertPendingScopeIdempotent 钉住幂等 + hits 累计 + 已处置不再累计。
// 这条很关键：内网扫描每轮都能摸到同一段，不幂等的话队列会被刷屏。
func TestUpsertPendingScopeIdempotent(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970201)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	created, err := as.UpsertPendingScope(taskID, "cidr", "10.0.3.0/24", "测试")
	if err != nil || !created {
		t.Fatalf("首次登记 created=%v err=%v，期望 true/nil", created, err)
	}
	created, err = as.UpsertPendingScope(taskID, "cidr", "10.0.3.0/24", "测试")
	if err != nil || created {
		t.Fatalf("重复登记 created=%v err=%v，期望 false/nil", created, err)
	}
	rows, err := as.ListPendingScope(taskID, false)
	if err != nil {
		t.Fatalf("列取失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("期望 1 条，实际 %d 条", len(rows))
	}
	if rows[0].Hits != 2 {
		t.Errorf("hits=%d，期望 2（重复发现要累计）", rows[0].Hits)
	}

	// 驳回后再发现：不该再累计 hits
	if _, err := as.DecidePendingScope(rows[0].ID, false); err != nil {
		t.Fatalf("驳回失败: %v", err)
	}
	if _, err := as.UpsertPendingScope(taskID, "cidr", "10.0.3.0/24", "测试"); err != nil {
		t.Fatalf("驳回后重复登记报错: %v", err)
	}
	got, err := as.GetPendingScope(rows[0].ID)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Hits != 2 {
		t.Errorf("驳回后 hits 变成 %d，期望仍为 2（已处置的不该再累计）", got.Hits)
	}
	if got.Status != "dismissed" {
		t.Errorf("status=%q，期望 dismissed（驳回不该被重复登记翻回去）", got.Status)
	}
}

// TestDecidePendingScopeOnlyMovesPending 钉住「已处置的不许改主意」。
func TestDecidePendingScopeOnlyMovesPending(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970202)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	as.UpsertPendingScope(taskID, "cidr", "10.0.4.0/24", "")
	rows, _ := as.ListPendingScope(taskID, false)
	id := rows[0].ID

	got, err := as.DecidePendingScope(id, true)
	if err != nil || got.Status != "approved" {
		t.Fatalf("批准失败: status=%q err=%v", got.Status, err)
	}
	// 再驳回：数据库层面不动（API 层负责返回 409）
	got, err = as.DecidePendingScope(id, false)
	if err != nil {
		t.Fatalf("二次处置报错: %v", err)
	}
	if got.Status != "approved" {
		t.Errorf("status 被改成 %q，期望仍为 approved（只迁移 pending 行）", got.Status)
	}
}

// TestScopeSegmentsOutsideBase 验 /24 聚合与基线过滤。
func TestScopeSegmentsOutsideBase(t *testing.T) {
	_, as := testStore(t)
	bases := []TaskScope{
		{Kind: "ip", Net: "10.0.188.0/24", Source: "manual"},
	}
	segs := as.ScopeSegmentsOutsideBase(bases, []string{
		"10.0.188.5",  // 基线内 → 不算
		"10.0.189.7",  // 外 → 10.0.189.0/24
		"10.0.189.99", // 同一段 → 去重
		"192.168.5.9", // 外 → 192.168.5.0/24
		"not-an-ip",   // 垃圾 → 跳过
	})
	want := map[string]bool{"10.0.189.0/24": true, "192.168.5.0/24": true}
	if len(segs) != len(want) {
		t.Fatalf("段数=%d 期望 %d: %v", len(segs), len(want), segs)
	}
	for _, s := range segs {
		if !want[s] {
			t.Errorf("多出来的段 %q", s)
		}
	}
}

// TestAddAutoScopeRegistersPendingForOutOfBaseIP 钉住：被拦的 IP 会进待授权队列，
// 不是静默消失。
func TestAddAutoScopeRegistersPendingForOutOfBaseIP(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970203)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	d.DB.Exec(`INSERT INTO task_scope(task_id, kind, net, source)
		VALUES($1,'ip','10.0.188.0/24','manual')`, taskID)

	// 范围外的 IP：不该进 task_scope，但该进待授权
	if err := as.AddAutoScope(taskID, "ip", "", "", "10.0.189.7"); err != nil {
		t.Fatalf("AddAutoScope 报错: %v", err)
	}
	var scopeN int
	d.DB.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND source='auto'`, taskID).Scan(&scopeN)
	if scopeN != 0 {
		t.Errorf("范围外 IP 被自动入范围了 %d 条", scopeN)
	}
	rows, _ := as.ListPendingScope(taskID, false)
	if len(rows) != 1 || rows[0].Value != "10.0.189.0/24" {
		t.Fatalf("待授权队列内容不对: %+v", rows)
	}
	if rows[0].Kind != "cidr" {
		t.Errorf("kind=%q，期望 cidr", rows[0].Kind)
	}
}

// TestCompanyScopeExpandsForGuard 钉住企业范围展开。
//
// 缺陷形态：企业功能建任务时只写一行 kind=company，而判据只认
// root_domain/subdomain/ip/cidr —— 不展开的话「关联了企业」的任务看到的
// 基线是空的，自动入范围一条都写不进去，而且因为 len(bases)!=0 连
// 「没有基线」那条日志都不打，完全静默。
func TestCompanyScopeExpandsForGuard(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970301)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	// 造一个企业 + 它的范围（域名一条 + 网段一条）
	var companyID int64
	stamp := fmt.Sprintf("%d", time.Now().UnixNano())
	err := d.DB.QueryRow(`INSERT INTO companies(name, nkey) VALUES($1,$1) RETURNING id`,
		"范围展开测试企业"+stamp).Scan(&companyID)
	if err != nil {
		t.Fatalf("建企业失败: %v", err)
	}
	defer d.DB.Exec(`DELETE FROM companies WHERE id=$1`, companyID)
	if _, err := d.DB.Exec(`INSERT INTO company_scope(company_id, kind, domain, raw)
		VALUES($1,'domain','corp-example.com','corp-example.com')`, companyID); err != nil {
		t.Fatalf("写企业域名范围失败: %v", err)
	}
	if _, err := d.DB.Exec(`INSERT INTO company_scope(company_id, kind, net, raw)
		VALUES($1,'cidr','192.168.77.0/24','192.168.77.0/24')`, companyID); err != nil {
		t.Fatalf("写企业网段范围失败: %v", err)
	}

	// 任务只关联企业（复现建任务时的真实形态）
	if _, err := d.DB.Exec(`INSERT INTO task_scope(task_id, kind, company_id, source, reason)
		VALUES($1,'company',$2,'manual','任务创建时关联企业')`, taskID, companyID); err != nil {
		t.Fatalf("写 company 范围失败: %v", err)
	}

	bases, rows, err := as.taskBaseBases(taskID)
	if err != nil {
		t.Fatalf("读基线失败: %v", err)
	}
	if rows != 1 {
		t.Fatalf("基线行数=%d 期望 1", rows)
	}
	sb := loadScopeBases(bases)
	if len(sb.roots) == 0 && len(sb.nets) == 0 {
		t.Fatal("企业范围没有展开 —— 判据为空，任务会一条范围都长不出来")
	}
	if !sb.belongs("www.corp-example.com", "") {
		t.Error("企业名下的域名没被判为在范围内")
	}
	if !sb.belongs("", "192.168.77.9") {
		t.Error("企业名下的网段没被判为在范围内")
	}
	// 反向：范围外的仍然拒绝
	if sb.belongs("winners.club", "") {
		t.Error("企业范围外的域名被放行了")
	}

	// 端到端：自动入范围现在能长出来
	if err := as.AddAutoScope(taskID, "subdomain", "api.corp-example.com", "", ""); err != nil {
		t.Fatalf("AddAutoScope 报错: %v", err)
	}
	var n int
	d.DB.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND source='auto'`, taskID).Scan(&n)
	if n != 1 {
		t.Errorf("企业任务自动入范围写了 %d 条，期望 1（这是被修掉的回归）", n)
	}
}

// TestApprovePendingScopeAtomic 钉住「先抢占再写范围」：并发只能有一个赢，
// 且赢的那个必须把原依据带进 task_scope。
func TestApprovePendingScopeAtomic(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970302)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	d.DB.Exec(`INSERT INTO task_scope(task_id, kind, domain, source) VALUES($1,'root_domain','base.example','manual')`, taskID)
	as.UpsertPendingScope(taskID, "root_domain", "other.example", "planner 理由：同一集团的站")

	rows, _ := as.ListPendingScope(taskID, false)
	id := rows[0].ID

	// 先批准
	got, err := as.ApprovePendingScope(id)
	if err != nil {
		t.Fatalf("批准失败: %v", err)
	}
	if got.Status != "approved" {
		t.Errorf("status=%q 期望 approved", got.Status)
	}

	// 再批准一次 → 必须报「已处置」，不能重复写
	if _, err := as.ApprovePendingScope(id); !errors.Is(err, ErrPendingScopeNotPending) {
		t.Errorf("重复批准应返回 ErrPendingScopeNotPending，实际 %v", err)
	}
	// 批准后驳回 → 同样拒绝（这是原先的竞态：范围已生效却记成驳回）
	if _, err := as.DismissPendingScope(id); !errors.Is(err, ErrPendingScopeNotPending) {
		t.Errorf("批准后驳回应返回 ErrPendingScopeNotPending，实际 %v", err)
	}

	// 原依据必须保留在 task_scope.reason 里
	var reason, source string
	if err := d.DB.QueryRow(`SELECT COALESCE(reason,''), source FROM task_scope
		WHERE task_id=$1 AND domain='other.example'`, taskID).Scan(&reason, &source); err != nil {
		t.Fatalf("批准后范围没写进去: %v", err)
	}
	if source != "manual" {
		t.Errorf("source=%q 期望 manual", source)
	}
	if !strings.Contains(reason, "同一集团的站") {
		t.Errorf("原始依据丢了: reason=%q", reason)
	}
}

// TestPendingScopeActivityWritten 钉住：首次登记会往任务动态推一条卡，
// 否则队列是黑洞（人不打开任务详情就永远不知道有东西在等）。
func TestPendingScopeActivityWritten(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970303)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	d.DB.Exec(`INSERT INTO task_scope(task_id, kind, net, source) VALUES($1,'ip','10.0.188.0/24','manual')`, taskID)
	d.DB.Exec(`DELETE FROM activity WHERE metadata->>'task_id' = $1`, fmt.Sprintf("%d", taskID))
	defer d.DB.Exec(`DELETE FROM activity WHERE metadata->>'task_id' = $1`, fmt.Sprintf("%d", taskID))

	// 范围外 IP → 拦下 + 登记 + 推卡
	if err := as.AddAutoScope(taskID, "ip", "", "", "10.0.199.7"); err != nil {
		t.Fatalf("AddAutoScope 报错: %v", err)
	}
	var n int
	d.DB.QueryRow(`SELECT count(*) FROM activity
		WHERE kind='pending_scope' AND metadata->>'task_id' = $1`, fmt.Sprintf("%d", taskID)).Scan(&n)
	if n != 1 {
		t.Fatalf("任务动态里没有待授权卡（找到 %d 条）—— 队列是黑洞", n)
	}

	// 同一网段再次被拦：不该再推卡（防刷屏）
	as.AddAutoScope(taskID, "ip", "", "", "10.0.199.8")
	d.DB.QueryRow(`SELECT count(*) FROM activity
		WHERE kind='pending_scope' AND metadata->>'task_id' = $1`, fmt.Sprintf("%d", taskID)).Scan(&n)
	if n != 1 {
		t.Errorf("重复发现又推了一张卡，共 %d 条 —— 会刷屏", n)
	}
}

// TestUpsertPendingScopeHitsCapped 钉住 hits 封顶，避免排序信号失效。
func TestUpsertPendingScopeHitsCapped(t *testing.T) {
	d, as := testStore(t)
	const taskID = int64(970304)
	ensureTestTask(t, d, taskID)
	defer dropTestTask(d, taskID)

	for i := 0; i < 120; i++ {
		if _, err := as.UpsertPendingScope(taskID, "cidr", "10.0.9.0/24", ""); err != nil {
			t.Fatalf("登记失败: %v", err)
		}
	}
	rows, _ := as.ListPendingScope(taskID, false)
	if len(rows) != 1 {
		t.Fatalf("应为 1 条，实际 %d", len(rows))
	}
	if rows[0].Hits != 99 {
		t.Errorf("hits=%d，期望封顶 99", rows[0].Hits)
	}
}

// TestNormalizePendingScopeSourceAndAutoApproveGuard 验证来源归一化与公共设施/类型护栏（无 DB 依赖）。
func TestNormalizePendingScopeSourceAndAutoApproveGuard(t *testing.T) {
	if got := NormalizePendingScopeSource("", "自动入范围时被归属校验拦下"); got != PendingSourceAutoGuard {
		t.Fatalf("期望 auto_guard，实际 %q", got)
	}
	if got := NormalizePendingScopeSource("", "侦察发现范围外网段"); got != PendingSourceReconCIDR {
		t.Fatalf("期望 recon_cidr，实际 %q", got)
	}
	if got := NormalizePendingScopeSource("", "同运营方关联域名"); got != PendingSourcePlanner {
		t.Fatalf("期望 planner，实际 %q", got)
	}
	if !IsNoisePendingSource("", "自动入范围时被归属校验拦下") {
		t.Fatal("自动归属拦截应识别为噪音")
	}
	if IsNoisePendingSource(PendingSourcePlanner, "同运营方关联域名") {
		t.Fatal("Planner 主动申请不应识别为噪音")
	}

	var nilStore *AssetStore
	if ok, _ := nilStore.ShouldAutoApprovePlannerScope(1, "root_domain", "example.com", ""); ok {
		t.Fatal("空 reason 不应自动放行")
	}
	if ok, _ := nilStore.ShouldAutoApprovePlannerScope(1, "cidr", "10.0.3.0/24", "扫网段"); ok {
		t.Fatal("cidr 网段不应自动放行")
	}
	if ok, _ := nilStore.ShouldAutoApprovePlannerScope(1, "ip", "10.0.3.0/24", "伪装 ip 的网段"); ok {
		t.Fatal("带斜杠的 ip 网段不应自动放行")
	}
	if ok, _ := nilStore.ShouldAutoApprovePlannerScope(1, "subdomain", "foo.amazonaws.com", "公共云域名"); ok {
		t.Fatal("公共基础设施域名不应自动放行")
	}
	if ok, _ := nilStore.ShouldAutoApprovePlannerScope(1, "company", "acme", "公司范围"); ok {
		t.Fatal("company 类型不应自动放行")
	}
}
