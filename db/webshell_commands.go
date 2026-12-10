package db

import (
	"context"
	"time"
)

// WebshellCommand 是 WebShell 页面终端的一行执行历史（sessions 表按 id 级联删除）。
type WebshellCommand struct {
	ID        int64     `json:"id"`
	SessionID int64     `json:"session_id"`
	Command   string    `json:"command"`
	Stdout    string    `json:"stdout"`
	Stderr    string    `json:"stderr"`
	Ms        int       `json:"ms"`
	OK        bool      `json:"ok"`
	CreatedAt time.Time `json:"created_at"`
}

// webshellCommandKeepPerSession 是每个会话保留的历史条数上限（写入后裁剪最旧的）。
const webshellCommandKeepPerSession = 500

// AddWebshellCommand 追加一条命令历史并裁剪到每会话上限。插入失败由调用方
// 决定是否忽略（历史不能影响命令本身的成败）。
func (d *DB) AddWebshellCommand(ctx context.Context, rec *WebshellCommand) error {
	if rec == nil || rec.SessionID <= 0 || d == nil {
		return nil
	}
	err := d.QueryRowContext(ctx, `
INSERT INTO webshell_commands(session_id, command, stdout, stderr, ms, ok)
VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		rec.SessionID, rec.Command, rec.Stdout, rec.Stderr, rec.Ms, rec.OK).Scan(&rec.ID)
	if err != nil {
		return err
	}
	// 裁剪是 best-effort：失败只影响体积，不影响已写入的历史。
	_, _ = d.ExecContext(ctx, `
DELETE FROM webshell_commands
WHERE session_id=$1 AND id NOT IN (
    SELECT id FROM webshell_commands WHERE session_id=$1 ORDER BY id DESC LIMIT $2
)`, rec.SessionID, webshellCommandKeepPerSession)
	return nil
}

// ListWebshellCommands 返回某会话最近 limit 条（新→旧）。
func (d *DB) ListWebshellCommands(ctx context.Context, sessionID int64, limit int) ([]*WebshellCommand, error) {
	if limit <= 0 || limit > webshellCommandKeepPerSession {
		limit = 100
	}
	rows, err := d.QueryContext(ctx, `
SELECT id, session_id, command, stdout, stderr, ms, ok, created_at
FROM webshell_commands WHERE session_id=$1 ORDER BY id DESC LIMIT $2`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*WebshellCommand, 0, limit)
	for rows.Next() {
		var c WebshellCommand
		if err := rows.Scan(&c.ID, &c.SessionID, &c.Command, &c.Stdout, &c.Stderr, &c.Ms, &c.OK, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// ClearWebshellCommands 清空某会话的人工执行历史。
func (d *DB) ClearWebshellCommands(ctx context.Context, sessionID int64) error {
	_, err := d.ExecContext(ctx, `DELETE FROM webshell_commands WHERE session_id=$1`, sessionID)
	return err
}
