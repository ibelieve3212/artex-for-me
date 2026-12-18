package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// IntentRecord 是一份「意图收敛记录」的索引。
//
// 内容本身落在磁盘上（data/intent-records/<task>/i<intent>.json.gz），
// 这张表只存「有没有记录、多大、工作区删没删」，供页面按任务翻。
// 把内容也塞进库里会让 PG 跟着工作区一起膨胀 —— 那是换个地方继续吃盘。
type IntentRecord struct {
	ID          int64
	TaskID      int64
	IntentID    int64
	Kind        string // intent | task_root
	State       string
	Summary     string
	RecordPath  string
	FileCount   int
	TotalBytes  int64
	FreedBytes  int64
	Deleted     bool
	Degraded    bool
	Missing     bool
	SearchText  string
	Error       string
	CreatedAt   time.Time
	CompletedAt *time.Time
}

const intentRecordCols = `id, task_id, intent_id, kind, state, summary, record_path, file_count,
	total_bytes, freed_bytes, deleted, degraded, missing, search_text, error, created_at, completed_at`

func scanIntentRecord(row interface{ Scan(...any) error }) (*IntentRecord, error) {
	r := &IntentRecord{}
	var completed sql.NullTime
	err := row.Scan(&r.ID, &r.TaskID, &r.IntentID, &r.Kind, &r.State, &r.Summary, &r.RecordPath,
		&r.FileCount, &r.TotalBytes, &r.FreedBytes, &r.Deleted, &r.Degraded, &r.Missing,
		&r.SearchText, &r.Error, &r.CreatedAt, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if completed.Valid {
		t := completed.Time
		r.CompletedAt = &t
	}
	return r, nil
}

// SaveIntentRecord 写入或更新索引。同一个 (task,intent) 只保留一条：
// 收敛失败重试时更新 error，成功时补上路径与体积。
func (d *DB) SaveIntentRecord(ctx context.Context, r IntentRecord) error {
	if r.Kind == "" {
		r.Kind = "intent"
	}
	_, err := d.ExecContext(ctx, `
INSERT INTO intent_records(task_id,intent_id,kind,state,summary,record_path,file_count,
	total_bytes,freed_bytes,deleted,degraded,missing,search_text,error,completed_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
ON CONFLICT (task_id,intent_id) DO UPDATE SET
	kind=EXCLUDED.kind,
	state=EXCLUDED.state, summary=EXCLUDED.summary, record_path=EXCLUDED.record_path,
	file_count=EXCLUDED.file_count, total_bytes=EXCLUDED.total_bytes,
	freed_bytes=EXCLUDED.freed_bytes, deleted=EXCLUDED.deleted,
	degraded=EXCLUDED.degraded, missing=EXCLUDED.missing,
	search_text=EXCLUDED.search_text, error=EXCLUDED.error,
	completed_at=EXCLUDED.completed_at`,
		r.TaskID, r.IntentID, r.Kind, r.State, r.Summary, r.RecordPath, r.FileCount,
		r.TotalBytes, r.FreedBytes, r.Deleted, r.Degraded, r.Missing, r.SearchText,
		r.Error, r.CompletedAt)
	return err
}

// ListIntentRecords 按任务翻记录；taskID <= 0 时返回最近的全部。
func (d *DB) ListIntentRecords(ctx context.Context, taskID int64, limit int) ([]IntentRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if taskID > 0 {
		rows, err = d.QueryContext(ctx, `SELECT `+intentRecordCols+`
FROM intent_records WHERE task_id=$1 AND missing=false ORDER BY intent_id DESC LIMIT $2`, taskID, limit)
	} else {
		rows, err = d.QueryContext(ctx, `SELECT `+intentRecordCols+`
FROM intent_records WHERE missing=false ORDER BY id DESC LIMIT $1`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IntentRecord{}
	for rows.Next() {
		r, err := scanIntentRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (d *DB) GetIntentRecord(ctx context.Context, id int64) (*IntentRecord, error) {
	return scanIntentRecord(d.QueryRowContext(ctx, `SELECT `+intentRecordCols+`
FROM intent_records WHERE id=$1`, id))
}

// MarkIntentRecordDeleted 在补删已记录工作区成功后只更新删除字段，
// 不覆盖原本的摘要、清单统计与检索文本。
func (d *DB) MarkIntentRecordDeleted(ctx context.Context, id int64, freedBytes int64) error {
	_, err := d.ExecContext(ctx, `
UPDATE intent_records
SET deleted = true, freed_bytes = $2, error = ''
WHERE id = $1`, id, freedBytes)
	return err
}

// SetIntentRecordError 记录补删阶段遇到的非致命错误（如目录被进程占用）。
func (d *DB) SetIntentRecordError(ctx context.Context, id int64, msg string) error {
	_, err := d.ExecContext(ctx, `
UPDATE intent_records SET error = $2 WHERE id = $1`, id, msg)
	return err
}

// SearchIntentRecords 按关键词检索意图记录，给 agent 的 intent_recall 用。
//
// 命中的是 search_text（摘要 + fact 摘要 + 文件路径的拼合），不读 json.gz ——
// 解压成百上千个文件做全文扫描不现实，而这份拼合文本已经覆盖了「哪个接口/
// 哪个脚本/哪条结论」这类检索意图。真正要看细节再按 record_path 打开。
func (d *DB) SearchIntentRecords(ctx context.Context, query string, taskID int64, limit int) ([]IntentRecord, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	pattern := "%" + strings.TrimSpace(query) + "%"
	var (
		rows *sql.Rows
		err  error
	)
	// 显式拆成两条 SQL，避免 `($2 = 0 OR task_id = $2)` 诱导 PG 选 generic plan
	// 放弃 idx_intent_records_task(task_id, intent_id DESC) 退回全表扫描。
	if taskID > 0 {
		rows, err = d.QueryContext(ctx, `SELECT `+intentRecordCols+`
FROM intent_records
WHERE task_id = $2
  AND missing = false
  AND (summary ILIKE $1 OR search_text ILIKE $1)
ORDER BY intent_id DESC LIMIT $3`, pattern, taskID, limit)
	} else {
		rows, err = d.QueryContext(ctx, `SELECT `+intentRecordCols+`
FROM intent_records
WHERE missing = false
  AND (summary ILIKE $1 OR search_text ILIKE $1)
ORDER BY id DESC LIMIT $2`, pattern, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IntentRecord{}
	for rows.Next() {
		r, err := scanIntentRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// PruneIntentRecords 删掉过期的索引，返回对应的记录文件路径供调用方清理。
//
// 文件与行分开清理是故意的：先删行、再删文件。反过来的话，进程崩在中间会
// 留下一堆没人认领的孤儿文件；而现在最坏情况是「行没了、文件还在」，下一轮
// 还能按照目录扫出来补删。
func (d *DB) PruneIntentRecords(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := d.QueryContext(ctx, `DELETE FROM intent_records
WHERE created_at < $1 RETURNING record_path`, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			continue
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, rows.Err()
}
