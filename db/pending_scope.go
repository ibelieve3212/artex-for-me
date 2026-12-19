package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PendingScope 来源常量：
//   - planner：Planner 主动调用 add_task_scope 申请跨基线扩容（高价值、需要关注）
//   - auto_guard：AddAutoScope 归属校验拦截到的范围外 IP，按 /24 汇总登记（低优先级噪音）
//   - recon_cidr：内网被动侦察发现的范围外 /24 网段（低优先级噪音）
const (
	PendingSourcePlanner   = "planner"
	PendingSourceAutoGuard = "auto_guard"
	PendingSourceReconCIDR = "recon_cidr"
)

// NormalizePendingScopeSource 兼容旧库里 source='' 的存量记录，按历史固定 reason 兜底归类。
func NormalizePendingScopeSource(source, reason string) string {
	switch strings.TrimSpace(source) {
	case PendingSourcePlanner, PendingSourceAutoGuard, PendingSourceReconCIDR:
		return strings.TrimSpace(source)
	}
	switch strings.TrimSpace(reason) {
	case "自动入范围时被归属校验拦下":
		return PendingSourceAutoGuard
	case "侦察发现范围外网段":
		return PendingSourceReconCIDR
	default:
		return PendingSourcePlanner
	}
}

// IsNoisePendingSource 判断一条 pending_scope 是否属于自动 /24 噪音来源。
func IsNoisePendingSource(source, reason string) bool {
	s := NormalizePendingScopeSource(source, reason)
	return s == PendingSourceAutoGuard || s == PendingSourceReconCIDR
}

// PendingScope 是一条【待授权范围】登记。
//
// 两个来源：
//   - add_task_scope 想加一条不归属于现有基线的范围（跨根域、跨网段）时
//     登记在这里等人批。不分流的话 planner 可以自己给自己发通行证。
//   - 内网被动侦察 / 自动归属校验发现基线之外的新网段时按 /24 聚合登记
//     （见 server.reconRegisterPendingScope / db.AddAutoScope）。
//
// 批准 = 人工以 source='manual' 写进 task_scope 扩范围；驳回 = 只翻状态，
// 同一条目不再累计 hits，防止同一网段被反复发现造成重复骚扰。
type PendingScope struct {
	ID        int64      `json:"id"`
	TaskID    int64      `json:"task_id"`
	TaskName  string     `json:"task_name,omitempty"` // 全局查询时附带任务名，方便直接识别与跳转
	Kind      string     `json:"kind"`                // cidr|root_domain|subdomain|ip
	Value     string     `json:"value"`               // 网段 10.0.3.0/24 或域名
	Status    string     `json:"status"`              // pending|approved|dismissed
	Hits      int        `json:"hits"`
	Reason    string     `json:"reason,omitempty"`
	Source    string     `json:"source"`              // planner|auto_guard|recon_cidr
	FirstSeen time.Time  `json:"first_seen"`
	LastSeen  time.Time  `json:"last_seen"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

const pendingScopeCols = `id, task_id, kind, value, status, hits, COALESCE(reason,''), COALESCE(source,''), first_seen, last_seen, decided_at`

func scanPendingScope(row interface{ Scan(...any) error }) (PendingScope, error) {
	var p PendingScope
	err := row.Scan(&p.ID, &p.TaskID, &p.Kind, &p.Value, &p.Status, &p.Hits,
		&p.Reason, &p.Source, &p.FirstSeen, &p.LastSeen, &p.DecidedAt)
	if err == nil {
		p.Source = NormalizePendingScopeSource(p.Source, p.Reason)
	}
	return p, err
}

// UpsertPendingScope 幂等登记一条待授权范围（兼容旧调用方，自动按 reason 推断 source）。
func (s *AssetStore) UpsertPendingScope(taskID int64, kind, value, reason string) (bool, error) {
	return s.UpsertPendingScopeWithSource(taskID, kind, value, reason, NormalizePendingScopeSource("", reason))
}

// UpsertPendingScopeWithSource 幂等登记一条待授权范围并显式记录来源：
// 新插入返回 created=true；已存在时仅当仍 pending 才 hits+1、刷新 last_seen（created=false）；
// 若之前是噪音条目、后续 Planner 带着明确 reason 主动提交，则升级为 planner 并覆盖 reason；
// 已 approved/dismissed 的条目不动（防止同一网段反复侦察造成重复骚扰）。
// taskID<=0 或 kind/value 为空 → no-op。
func (s *AssetStore) UpsertPendingScopeWithSource(taskID int64, kind, value, reason, source string) (bool, error) {
	if taskID <= 0 || kind == "" || value == "" {
		return false, nil
	}
	source = NormalizePendingScopeSource(source, reason)
	var id int64
	err := s.db.QueryRow(`
INSERT INTO pending_scope(task_id, kind, value, reason, source) VALUES ($1, $2, $3, NULLIF($4,''), $5)
ON CONFLICT (task_id, kind, value) DO NOTHING
RETURNING id`, taskID, kind, value, reason, source).Scan(&id)
	if err == nil {
		return true, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}
	// hits 封顶：这个数字是用来排序「先看谁」的，跑几百轮后无限增长就
	// 只剩噪音（任何网段都会撞到上限，排序失效）。封在 99 足够区分冷热。
	// 若 Planner 带着理由再次提交同一目标，刷新 reason 并将来源升级为 planner。
	if source == PendingSourcePlanner && strings.TrimSpace(reason) != "" {
		if _, err := s.db.Exec(`
UPDATE pending_scope
SET hits = LEAST(hits + 1, 99), last_seen = now(), source = $4, reason = $5
WHERE task_id=$1 AND kind=$2 AND value=$3 AND status='pending'`, taskID, kind, value, source, strings.TrimSpace(reason)); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := s.db.Exec(`
UPDATE pending_scope SET hits = LEAST(hits + 1, 99), last_seen = now()
WHERE task_id=$1 AND kind=$2 AND value=$3 AND status='pending'`, taskID, kind, value); err != nil {
		return false, err
	}
	return false, nil
}

// PendingScopeSummary 汇总跨任务或单任务的待授权计数（区分 Planner 申请与自动 /24 噪音）。
type PendingScopeSummary struct {
	Total      int `json:"total"`
	Planner    int `json:"planner"`
	AutoNoise  int `json:"auto_noise"`
}

const pendingNoiseSQL = `(ps.source IN ('auto_guard','recon_cidr') OR (COALESCE(ps.source,'') = '' AND COALESCE(ps.reason,'') IN ('自动入范围时被归属校验拦下','侦察发现范围外网段')))`

// PendingScopeCounts 统计待授权条目数（只计未删除任务的 pending 记录）。
// taskID > 0 时只统计单个任务，taskID <= 0 时统计全局。
func (s *AssetStore) PendingScopeCounts(taskID int64) (PendingScopeSummary, error) {
	var sum PendingScopeSummary
	q := `
SELECT
  COUNT(*) AS total,
  COUNT(*) FILTER (WHERE NOT ` + pendingNoiseSQL + `) AS planner,
  COUNT(*) FILTER (WHERE ` + pendingNoiseSQL + `) AS auto_noise
FROM pending_scope ps
JOIN tasks t ON t.id = ps.task_id AND t.deleted_at IS NULL
WHERE ps.status = 'pending'`
	var args []any
	if taskID > 0 {
		q += ` AND ps.task_id = $1`
		args = append(args, taskID)
	}
	err := s.db.QueryRow(q, args...).Scan(&sum.Total, &sum.Planner, &sum.AutoNoise)
	return sum, err
}

// ListGlobalPendingScope 跨任务列出待授权登记（未删除任务），供全局审批中心与红点使用。
// sourceFilter 可选："all" | "planner" | "noise"。
func (s *AssetStore) ListGlobalPendingScope(includeDecided bool, taskID int64, sourceFilter string, limit int) ([]PendingScope, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `
SELECT ps.id, ps.task_id, COALESCE(t.name,''), ps.kind, ps.value, ps.status, ps.hits,
       COALESCE(ps.reason,''), COALESCE(ps.source,''), ps.first_seen, ps.last_seen, ps.decided_at
FROM pending_scope ps
JOIN tasks t ON t.id = ps.task_id AND t.deleted_at IS NULL
WHERE 1=1`
	var args []any
	idx := 1
	if !includeDecided {
		q += ` AND ps.status = 'pending'`
	}
	if taskID > 0 {
		q += fmt.Sprintf(` AND ps.task_id = $%d`, idx)
		args = append(args, taskID)
		idx++
	}
	switch strings.ToLower(strings.TrimSpace(sourceFilter)) {
	case "planner":
		q += ` AND NOT ` + pendingNoiseSQL
	case "noise", "auto_noise":
		q += ` AND ` + pendingNoiseSQL
	}
	// Planner 主动申请置顶，同类内按最近发现时间倒序。
	q += fmt.Sprintf(` ORDER BY (CASE WHEN %s THEN 1 ELSE 0 END) ASC, ps.last_seen DESC, ps.id DESC LIMIT $%d`, pendingNoiseSQL, idx)
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingScope{}
	for rows.Next() {
		var p PendingScope
		if err := rows.Scan(&p.ID, &p.TaskID, &p.TaskName, &p.Kind, &p.Value, &p.Status, &p.Hits,
			&p.Reason, &p.Source, &p.FirstSeen, &p.LastSeen, &p.DecidedAt); err != nil {
			return nil, err
		}
		p.Source = NormalizePendingScopeSource(p.Source, p.Reason)
		out = append(out, p)
	}
	return out, rows.Err()
}

// DismissNoisePendingScope 一键驳回指定任务（taskID>0）或全局（taskID<=0）中仍处于 pending 的自动 /24 噪音条目。
func (s *AssetStore) DismissNoisePendingScope(taskID int64) (int64, error) {
	q := `
UPDATE pending_scope ps
SET status = 'dismissed', decided_at = now()
FROM tasks t
WHERE ps.task_id = t.id AND t.deleted_at IS NULL
  AND ps.status = 'pending'
  AND ` + pendingNoiseSQL
	var args []any
	if taskID > 0 {
		q += ` AND ps.task_id = $1`
		args = append(args, taskID)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// CountAutoApprovedScope 统计单个任务中通过护栏自动放行（source='auto_approved'）的 scope 条数，用于配额熔断。
func (s *AssetStore) CountAutoApprovedScope(taskID int64) (int, error) {
	if taskID <= 0 {
		return 0, nil
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM task_scope WHERE task_id=$1 AND source='auto_approved'`, taskID).Scan(&n)
	return n, err
}

// AutoApproveScopePolicy 控制 Planner 调用 add_task_scope 时的护栏式自动放行策略。
type AutoApproveScopePolicy struct {
	Enabled      bool     `json:"enabled"`
	MaxPerTask   int      `json:"max_per_task"`
	DenySuffixes []string `json:"deny_suffixes,omitempty"`
}

// DefaultAutoApproveScopeMax 单任务自动放行默认上限，防止沿外链发散成范围雪球。
const DefaultAutoApproveScopeMax = 10

// Setting keys for scope auto-approval (stored in settings table).
const (
	SettingScopeAutoApproveEnabled = "scope.auto_approve_enabled"
	SettingScopeAutoApproveMax     = "scope.auto_approve_max"
)

// AutoApproveScopePolicy 从 settings 表读取生效的自动授权策略（默认开启，单任务上限 10）。
func (s *AssetStore) AutoApproveScopePolicy() AutoApproveScopePolicy {
	pol := AutoApproveScopePolicy{
		Enabled:    true,
		MaxPerTask: DefaultAutoApproveScopeMax,
	}
	if s == nil || s.db == nil {
		return pol
	}
	pol.Enabled = s.db.GetBool(SettingScopeAutoApproveEnabled, true)
	if raw, ok, err := s.db.GetSetting(SettingScopeAutoApproveMax); err == nil && ok {
		raw = strings.TrimSpace(raw)
		if raw != "" {
			var n int
			if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n > 0 {
				pol.MaxPerTask = n
			}
		}
	}
	return pol
}

// ShouldAutoApprovePlannerScope 对 Planner 主动调用 add_task_scope 申请的跨基线目标做护栏判定。
//
// 放行必须同时满足：
//  1. 全局开关已开启；
//  2. reason 非空（审计有据）；
//  3. 仅限 root_domain / subdomain / ip（cidr 网段与 company/icp/keyword 仍走人工审批，防止一次放开大片 IP）；
//  4. 域名不命中公共云 / CDN / 代码托管等公共设施黑名单（IsPublicHost）；
//  5. 该任务已自动放行条数未达单任务上限（防跑偏熔断）。
func (s *AssetStore) ShouldAutoApprovePlannerScope(taskID int64, kind, value, reason string) (bool, string) {
	pol := s.AutoApproveScopePolicy()
	if !pol.Enabled {
		return false, "未开启自动授权"
	}
	if strings.TrimSpace(reason) == "" {
		return false, "缺少申请依据"
	}
	switch kind {
	case "root_domain", "subdomain":
		if IsPublicHost(stripHostPort(value)) {
			return false, "命中公共基础设施/CDN 黑名单，需人工审批"
		}
	case "ip":
		if strings.Contains(value, "/") {
			return false, "网段类型需人工审批"
		}
	default:
		return false, fmt.Sprintf("类型 %s 需人工审批", kind)
	}
	used, err := s.CountAutoApprovedScope(taskID)
	if err != nil {
		return false, "读取自动授权配额失败"
	}
	if pol.MaxPerTask > 0 && used >= pol.MaxPerTask {
		return false, fmt.Sprintf("已达单任务自动授权上限(%d条)，转人工审批", pol.MaxPerTask)
	}
	return true, ""
}

// ListPendingScope 列出一个任务的待授权登记；includeDecided=false 只给 pending。
func (s *AssetStore) ListPendingScope(taskID int64, includeDecided bool) ([]PendingScope, error) {
	query := `SELECT ` + pendingScopeCols + ` FROM pending_scope ps WHERE task_id=$1`
	if !includeDecided {
		query += ` AND status='pending'`
	}
	query += ` ORDER BY (CASE WHEN ` + pendingNoiseSQL + ` THEN 1 ELSE 0 END) ASC, last_seen DESC, id DESC`
	rows, err := s.db.Query(query, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingScope{}
	for rows.Next() {
		p, err := scanPendingScope(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPendingScope 单条读取；不存在返回 sql.ErrNoRows。
func (s *AssetStore) GetPendingScope(id int64) (PendingScope, error) {
	return scanPendingScope(s.db.QueryRow(
		`SELECT `+pendingScopeCols+` FROM pending_scope WHERE id=$1`, id))
}

// DecidePendingScope 处置一条登记：approve→approved，否则 dismissed，写 decided_at。
// 只迁移 status='pending' 的行 —— 重复或冲突的决定不改变原状，返回条目现状，
// 调用方比对 Status 即可识别冲突（见 server.pendingScopeDecide）。
func (s *AssetStore) DecidePendingScope(id int64, approve bool) (PendingScope, error) {
	status := "dismissed"
	if approve {
		status = "approved"
	}
	if _, err := s.db.Exec(`
UPDATE pending_scope SET status=$2, decided_at=now() WHERE id=$1 AND status='pending'`,
		id, status); err != nil {
		return PendingScope{}, err
	}
	return s.GetPendingScope(id)
}

// ErrPendingScopeNotPending 表示这条登记已经被处置过，本次决定没生效。
var ErrPendingScopeNotPending = errors.New("pending scope 已被处置")

// ApprovePendingScope 原子地「抢占登记 + 写入范围」。
//
// 顺序必须是这样，不能先查后做：两个并发请求都能通过前一次 Get 的
// status='pending' 检查，一个 approve 一个 dismiss 时会出现「范围已经生效、
// 记录却写着已驳回」。这里用 UPDATE ... WHERE status='pending' RETURNING
// 抢占，抢不到就直接放弃，把并发压成一条线。
//
// 原始依据（planner 填的 reason）一并带进 task_scope，事后能看出为什么扩。
// 写入来源是 manual 而不是 agent：agent 行正是归属校验认定的「可信基线」，
// 写成 agent 等于 planner 自己给自己发通行证。
func (s *AssetStore) ApprovePendingScope(id int64) (PendingScope, error) {
	var (
		pend PendingScope
	)
	tx, err := s.db.Begin()
	if err != nil {
		return pend, err
	}
	defer tx.Rollback() //nolint:errcheck

	err = tx.QueryRow(`
UPDATE pending_scope SET status='approved', decided_at=now()
WHERE id=$1 AND status='pending'
RETURNING `+pendingScopeCols,
		id).Scan(&pend.ID, &pend.TaskID, &pend.Kind, &pend.Value, &pend.Status,
		&pend.Hits, &pend.Reason, &pend.Source, &pend.FirstSeen, &pend.LastSeen, &pend.DecidedAt)
	if err == sql.ErrNoRows {
		return PendingScope{}, ErrPendingScopeNotPending
	}
	if err != nil {
		return pend, err
	}
	pend.Source = NormalizePendingScopeSource(pend.Source, pend.Reason)

	reason := strings.TrimSpace(pend.Reason)
	if reason == "" {
		reason = "人工批准待授权范围"
	} else {
		reason = "人工批准：" + reason
	}
	scoped := &AssetStore{db: s.db, company: s.company, tx: tx}
	if _, err := scoped.AddAgentScope(pend.TaskID, pend.Kind, pend.Value, reason, "manual"); err != nil {
		// 写范围失败 → 整笔回滚，登记保持 pending，人还能重试。
		return PendingScope{}, err
	}
	if err := tx.Commit(); err != nil {
		return PendingScope{}, err
	}
	return pend, nil
}

// DismissPendingScope 驳回一条登记。同样先抢占再翻状态，语义与 Approve 对齐。
func (s *AssetStore) DismissPendingScope(id int64) (PendingScope, error) {
	p, err := scanPendingScope(s.db.QueryRow(`
UPDATE pending_scope SET status='dismissed', decided_at=now()
WHERE id=$1 AND status='pending'
RETURNING `+pendingScopeCols, id))
	if err == sql.ErrNoRows {
		return PendingScope{}, ErrPendingScopeNotPending
	}
	return p, err
}

// ActivitySummary 是待授权登记在任务动态里的那种卡的摘要前缀，前端可以按它
// 分组渲染。写 activity 而不是只落表，是因为整个机制的前提是「人要看见并批准」：
// 只落表的话，没人打开任务详情就永远不会知道有东西在等。
const pendingScopeActivityKind = "pending_scope"

// InsertPendingScopeActivity 往任务动态里推一条「新网段待授权」的卡。
// 只在首次登记时调用（created=true），重复发现只累计 hits，不然内网扫描每轮
// 都能摸到同一段，通知会被刷屏。
func (s *AssetStore) InsertPendingScopeActivity(taskID int64, segments []string) error {
	if taskID <= 0 || len(segments) == 0 {
		return nil
	}
	var expID int64
	if err := s.db.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`,
		taskID).Scan(&expID); err != nil {
		return err
	}
	summary := fmt.Sprintf("发现 %d 个范围外目标，等待授权后才会纳入测试范围", len(segments))
	detail := strings.Join(segments, "\n")
	_, err := s.db.Exec(`
INSERT INTO activity(exploration_id, worker, kind, summary, detail, metadata)
VALUES ($1, 'scope-guard', $2, $3, $4, jsonb_build_object('task_id',$5::bigint,'segments',$6::text[]))`,
		expID, pendingScopeActivityKind, summary, detail, taskID, segments)
	return err
}

// InsertScopeApprovedActivity 往任务动态里写一条「范围已批准/已自动放行」记录，
// 让用户与 Planner 都能清楚看到本次扩容的依据与来源。
func (s *AssetStore) InsertScopeApprovedActivity(taskID int64, items []string, auto bool, reason string) error {
	if taskID <= 0 || len(items) == 0 {
		return nil
	}
	var expID int64
	if err := s.db.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`,
		taskID).Scan(&expID); err != nil {
		return err
	}
	prefix := "已批准范围扩容"
	worker := "user"
	if auto {
		prefix = "护栏自动放行范围扩容"
		worker = "scope-guard"
	}
	summary := fmt.Sprintf("%s（%d 项）：%s", prefix, len(items), strings.Join(items, "、"))
	if len([]rune(summary)) > 180 {
		summary = string([]rune(summary)[:180]) + "…"
	}
	detail := strings.Join(items, "\n")
	if r := strings.TrimSpace(reason); r != "" {
		detail += "\n\n依据：" + r
	}
	_, err := s.db.Exec(`
INSERT INTO activity(exploration_id, worker, kind, summary, detail, metadata)
VALUES ($1, $2, 'scope_approved', $3, $4, jsonb_build_object('task_id',$5::bigint,'auto',$6::boolean,'items',$7::text[]))`,
		expID, worker, summary, detail, taskID, auto, items)
	return err
}
