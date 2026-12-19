package db

import "time"

// TaskMainSession is one task-level main-agent conversation segment. Unlike the
// generic chat page threads (conversations table), a task's 主 Agent console lives
// in the task's activity stream (worker='mainagent', segmented by main_seg).
type TaskMainSession struct {
	TaskID    int64     `json:"task_id"`
	TaskTitle string    `json:"task_title"`
	Seg       int       `json:"seg"`
	UserTurns int       `json:"user_turns"`
	LastAt    time.Time `json:"last_at"`
}

// ListTaskMainSessions lists every active task's main-agent conversation
// segments that contain at least one human message, newest activity first.
func (d *DB) ListTaskMainSessions() ([]TaskMainSession, error) {
	rows, err := d.Query(`
SELECT t.id,
       COALESCE(NULLIF(t.name,''), NULLIF(t.description,''), ''),
       COALESCE(a.main_seg, 0) AS seg,
       COUNT(*) FILTER (WHERE a.kind='user') AS user_turns,
       MAX(a.created_at) AS last_at
FROM activity a
JOIN tasks t ON t.exploration_id = a.exploration_id
WHERE a.worker='mainagent'
  AND t.deleted_at IS NULL
  AND t.archived_at IS NULL
GROUP BY t.id, t.name, t.description, COALESCE(a.main_seg, 0)
HAVING COUNT(*) FILTER (WHERE a.kind='user') > 0
ORDER BY last_at DESC
LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskMainSession{}
	for rows.Next() {
		var s TaskMainSession
		if err := rows.Scan(&s.TaskID, &s.TaskTitle, &s.Seg, &s.UserTurns, &s.LastAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
