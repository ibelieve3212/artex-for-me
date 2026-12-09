package db

import "time"

// 触发式专家运行的持久化队列。
//
// 背景：P3 触发（finding / goal / tool / interval / task-created）原先只有进程内
// 内存队列（Server.triggerQ）。病在重启：后端被 SIGTERM 时，队列里还没跑的触发
// 全部蒸发，正在跑的那条会话被砍在半路 —— 而「已派发」的去重标记通常已经落库，
// 于是这条活既没跑完、也不会再被派第二次，表现为「自动入库 / 验证」永久卡壳。
// 用户看到的就是会话停在一句「（运行被中断：服务正在重启…）」。
//
// 这张表把队列落库，让重启后能把未完成的行重新捡起来：
//
//	pending  → 排了队还没开跑
//	running  → 已经开始跑（重启后如果还是 running，说明被中断，要续跑）
//	done     → 正常结束
//	failed   → 跑完但失败（不自动重试，避免坏输入反复烧 token）
//
// 续跑用的是同一个 conversation_id：会话记录（conversation_activities）本来就
// 落库了，带同一会话再发一轮「继续」就能从 transcript 接着往下走，而不是从头来。
type TriggerRun struct {
	ID             int64      `json:"id"`
	AgentKey       string     `json:"agent_key"`
	Title          string     `json:"title"`
	Message        string     `json:"message"`
	TaskID         int64      `json:"task_id"`
	TaskDesc       string     `json:"task_desc"`
	TaskGoal       string     `json:"task_goal"`
	Mergeable      bool       `json:"mergeable"`
	State          string     `json:"state"`
	ConversationID *int64     `json:"conversation_id,omitempty"`
	Attempts       int        `json:"attempts"`
	LastError      string     `json:"last_error"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

const triggerRunsSchema = `
CREATE TABLE IF NOT EXISTS trigger_runs (
    id              BIGSERIAL PRIMARY KEY,
    agent_key       TEXT NOT NULL,
    title           TEXT NOT NULL DEFAULT '',
    message         TEXT NOT NULL DEFAULT '',
    task_id         BIGINT NOT NULL DEFAULT 0,
    task_desc       TEXT NOT NULL DEFAULT '',
    task_goal       TEXT NOT NULL DEFAULT '',
    mergeable       BOOLEAN NOT NULL DEFAULT false,
    state           TEXT NOT NULL DEFAULT 'pending'
                    CHECK (state IN ('pending','running','done','failed')),
    conversation_id BIGINT REFERENCES conversations(id) ON DELETE SET NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at      TIMESTAMPTZ,
    finished_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_trigger_runs_unfinished
    ON trigger_runs(state, id) WHERE state IN ('pending','running');
CREATE INDEX IF NOT EXISTS idx_trigger_runs_conversation
    ON trigger_runs(conversation_id) WHERE conversation_id IS NOT NULL;
`

const triggerRunsCols = `id, agent_key, title, message, task_id, task_desc, task_goal,
mergeable, state, conversation_id, attempts, last_error, created_at, started_at, finished_at`

// EnsureTriggerRunsTable 建表（幂等）。启动时调一次。
func (d *DB) EnsureTriggerRunsTable() error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(triggerRunsSchema); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueTriggerRun 把一条待跑的触发落库，返回行 id。
//
// 落库失败不该拦掉本次触发 —— 那等于让「数据库抖一下」变成「这条活彻底不干」。
// 调用方拿到 0 就按纯内存处理（行为退回改造前）。
func (d *DB) EnqueueTriggerRun(r *TriggerRun) (int64, error) {
	var id int64
	err := d.QueryRow(`
INSERT INTO trigger_runs(agent_key,title,message,task_id,task_desc,task_goal,mergeable,state)
VALUES ($1,$2,$3,$4,$5,$6,$7,'pending') RETURNING id`,
		r.AgentKey, r.Title, r.Message, r.TaskID, r.TaskDesc, r.TaskGoal, r.Mergeable).Scan(&id)
	return id, err
}

// StartTriggerRun 把一行标成 running 并绑定会话。
func (d *DB) StartTriggerRun(id, conversationID int64) error {
	if id <= 0 {
		return nil
	}
	_, err := d.Exec(`
UPDATE trigger_runs
SET state='running', conversation_id=$2, attempts=attempts+1, started_at=COALESCE(started_at, now())
WHERE id=$1`, id, conversationID)
	return err
}

// FinishTriggerRun 收尾：done / failed。
//
// state=="running" 是特例：表示「没跑完但也不要封账」（服务正在关、手动停）。
// 此时什么都不写，让行保持 running，下次启动被 UnfinishedTriggerRuns 捡回来续跑。
func (d *DB) FinishTriggerRun(id int64, state, reason string) error {
	if id <= 0 || state == "running" {
		return nil
	}
	if state != "done" && state != "failed" {
		if state == "completed" { // 容错：调用方若直传会话终态
			state = "done"
		} else {
			state = "failed"
		}
	}
	_, err := d.Exec(`
UPDATE trigger_runs SET state=$2, last_error=$3, finished_at=now() WHERE id=$1`, id, state, reason)
	return err
}

// UnfinishedTriggerRuns 取上次进程留下的未完成触发。
//
// running 的行表示当时正在跑、被重启打断 —— 调用方要带 conversation_id 续跑。
// pending 的行表示排了队但没轮到 —— 重新入队即可。
func (d *DB) UnfinishedTriggerRuns() ([]TriggerRun, error) {
	rows, err := d.Query(`
SELECT ` + triggerRunsCols + `
FROM trigger_runs
WHERE state IN ('pending','running')
ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TriggerRun
	for rows.Next() {
		var r TriggerRun
		if err := rows.Scan(&r.ID, &r.AgentKey, &r.Title, &r.Message, &r.TaskID,
			&r.TaskDesc, &r.TaskGoal, &r.Mergeable, &r.State, &r.ConversationID,
			&r.Attempts, &r.LastError, &r.CreatedAt, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AbandonTriggerRun 把一行标成 failed 并写明原因（用于超过重试上限的残留）。
func (d *DB) AbandonTriggerRun(id int64, reason string) error {
	return d.FinishTriggerRun(id, "failed", reason)
}
