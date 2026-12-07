package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PendingScope 是一条【待授权范围】登记。
//
// 两个来源：
//   - add_task_scope 想加一条不归属于现有基线的范围（跨根域、跨网段）时
//     登记在这里等人批。不分流的话 planner 可以自己给自己发通行证。
//   - 内网被动侦察发现基线之外的新网段时按 /24 聚合登记
//     （见 server.reconRegisterPendingScope）。
//
// 批准 = 人工以 source='manual' 写进 task_scope 扩范围；驳回 = 只翻状态，
// 同一条目不再累计 hits，防止同一网段被反复发现造成重复骚扰。
type PendingScope struct {
	ID        int64      `json:"id"`
	TaskID    int64      `json:"task_id"`
	Kind      string     `json:"kind"`   // cidr|root_domain|subdomain|ip
	Value     string     `json:"value"`  // 网段 10.0.3.0/24 或域名
	Status    string     `json:"status"` // pending|approved|dismissed
	Hits      int        `json:"hits"`
	Reason    string     `json:"reason,omitempty"`
	FirstSeen time.Time  `json:"first_seen"`
	LastSeen  time.Time  `json:"last_seen"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

const pendingScopeCols = `id, task_id, kind, value, status, hits, COALESCE(reason,''), first_seen, last_seen, decided_at`

func scanPendingScope(row interface{ Scan(...any) error }) (PendingScope, error) {
	var p PendingScope
	err := row.Scan(&p.ID, &p.TaskID, &p.Kind, &p.Value, &p.Status, &p.Hits,
		&p.Reason, &p.FirstSeen, &p.LastSeen, &p.DecidedAt)
	return p, err
}

// UpsertPendingScope 幂等登记一条待授权范围：新插入返回 created=true；
// 已存在时仅当仍 pending 才 hits+1、刷新 last_seen（created=false）；
// 已 approved/dismissed 的条目不动（防止同一网段反复侦察造成重复骚扰）。
// taskID<=0 或 kind/value 为空 → no-op。
func (s *AssetStore) UpsertPendingScope(taskID int64, kind, value, reason string) (bool, error) {
	if taskID <= 0 || kind == "" || value == "" {
		return false, nil
	}
	var id int64
	err := s.db.QueryRow(`
INSERT INTO pending_scope(task_id, kind, value, reason) VALUES ($1, $2, $3, NULLIF($4,''))
ON CONFLICT (task_id, kind, value) DO NOTHING
RETURNING id`, taskID, kind, value, reason).Scan(&id)
	if err == nil {
		return true, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}
	// hits 封顶：这个数字是用来排序「先看谁」的，跑几百轮后无限增长就
	// 只剩噪音（任何网段都会撞到上限，排序失效）。封在 99 足够区分冷热。
	if _, err := s.db.Exec(`
UPDATE pending_scope SET hits = LEAST(hits + 1, 99), last_seen = now()
WHERE task_id=$1 AND kind=$2 AND value=$3 AND status='pending'`, taskID, kind, value); err != nil {
		return false, err
	}
	return false, nil
}

// ListPendingScope 列出一个任务的待授权登记；includeDecided=false 只给 pending。
func (s *AssetStore) ListPendingScope(taskID int64, includeDecided bool) ([]PendingScope, error) {
	query := `SELECT ` + pendingScopeCols + ` FROM pending_scope WHERE task_id=$1`
	if !includeDecided {
		query += ` AND status='pending'`
	}
	query += ` ORDER BY last_seen DESC, id`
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
RETURNING id, task_id, kind, value, status, hits, COALESCE(reason,''), first_seen, last_seen, decided_at`,
		id).Scan(&pend.ID, &pend.TaskID, &pend.Kind, &pend.Value, &pend.Status,
		&pend.Hits, &pend.Reason, &pend.FirstSeen, &pend.LastSeen, &pend.DecidedAt)
	if err == sql.ErrNoRows {
		return PendingScope{}, ErrPendingScopeNotPending
	}
	if err != nil {
		return pend, err
	}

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
	summary := fmt.Sprintf("发现 %d 个范围外网段，等待授权后才会纳入测试范围", len(segments))
	detail := strings.Join(segments, "\n")
	_, err := s.db.Exec(`
INSERT INTO activity(exploration_id, worker, kind, summary, detail, metadata)
VALUES ($1, 'scope-guard', $2, $3, $4, jsonb_build_object('task_id',$5::bigint,'segments',$6::text[]))`,
		expID, pendingScopeActivityKind, summary, detail, taskID, segments)
	return err
}
