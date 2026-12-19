package db

import (
	"database/sql"
	"time"
)

// ConvTokenSummary is one conversation's token total (sum of its kind='result'
// rows) with its profile + created_at, used to merge conversation usage into the
// dashboard's per-profile / daily token stats (which otherwise cover only tasks).
type ConvTokenSummary struct {
	LLMProfileID     *int64 `json:"llm_profile_id"`
	CreatedAt        string `json:"created_at"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// ConversationTokenSummaries returns one row per conversation with its summed
// result-row token usage (0 for conversations with no completed run yet).
func (d *DB) ConversationTokenSummaries() ([]ConvTokenSummary, error) {
	rows, err := d.Query(`
SELECT c.llm_profile_id, c.created_at::text,
       COALESCE(sum(ca.input_tokens),0), COALESCE(sum(ca.output_tokens),0),
       COALESCE(sum(ca.cache_read_tokens),0), COALESCE(sum(ca.cache_write_tokens),0)
FROM conversations c
LEFT JOIN conversation_activities ca ON ca.conversation_id = c.id AND ca.kind = 'result'
GROUP BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConvTokenSummary{}
	for rows.Next() {
		var s ConvTokenSummary
		var pid sql.NullInt64
		if err := rows.Scan(&pid, &s.CreatedAt, &s.InputTokens, &s.OutputTokens, &s.CacheReadTokens, &s.CacheWriteTokens); err != nil {
			return nil, err
		}
		if pid.Valid {
			v := pid.Int64
			s.LLMProfileID = &v
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Conversation is one ChatGPT-style chat thread bound to an agent key. It lives
// independent of the pentest exploration graph — see schema.sql §I.
type Conversation struct {
	ID       int64  `json:"id"`
	AgentKey string `json:"agent_key"`
	Title    string `json:"title"`
	// TaskID（可空）把触发式专家运行的会话绑到触发它的任务（任务页「专家」分组按它反查）。
	TaskID *int64 `json:"task_id,omitempty"`
	// WebShellSessionID（可空）把会话绑到一个立足点会话（sessions.id）：该会话的 agent
	// 才能操作这条马（webshell 工具按它做门控），WebShell 页的「用 AI 对话操作」建的会话带它。
	WebShellSessionID *int64 `json:"webshell_session_id,omitempty"`
	// C2SessionID（可空）把对话绑到一条内置 C2 会话（c2_sessions.id）：该对话的
	// agent 才能对这条会话下发任务（c2_exec 的会话级门控）。
	C2SessionID  *int64     `json:"c2_session_id,omitempty"`
	LLMProfileID *int64     `json:"llm_profile_id,omitempty"`
	Pinned       bool       `json:"pinned"`
	PinnedAt     *time.Time `json:"pinned_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// ConversationPatch updates only the fields whose pointers are non-nil.
type ConversationPatch struct {
	Title  *string
	Pinned *bool
}

const convCols = `id, agent_key, title, task_id, webshell_session_id, c2_session_id, llm_profile_id, pinned_at, created_at, updated_at`

func scanConv(row interface{ Scan(...any) error }) (Conversation, error) {
	var c Conversation
	var taskID, wsID, c2ID sql.NullInt64
	var pinnedAt sql.NullTime
	err := row.Scan(&c.ID, &c.AgentKey, &c.Title, &taskID, &wsID, &c2ID,
		&c.LLMProfileID, &pinnedAt, &c.CreatedAt, &c.UpdatedAt)
	if taskID.Valid {
		v := taskID.Int64
		c.TaskID = &v
	}
	if wsID.Valid {
		v := wsID.Int64
		c.WebShellSessionID = &v
	}
	if c2ID.Valid {
		v := c2ID.Int64
		c.C2SessionID = &v
	}
	if pinnedAt.Valid {
		c.Pinned = true
		c.PinnedAt = &pinnedAt.Time
	}
	return c, err
}

// CreateConversation opens a new chat thread for agentKey with an initial title.
// llmProfileID may be nil to use the globally active profile.
func (d *DB) CreateConversation(agentKey, title string, llmProfileID *int64) (*Conversation, error) {
	return d.createConversation(agentKey, title, llmProfileID, 0, 0, 0)
}

// CreateTaskConversation 与 CreateConversation 相同，额外把会话绑定到触发它的任务
// （触发式专家运行：finding / 工具 / 目标 / 超时 / 任务创建触发）。
// 任务页的「专家」分组按 conversations.task_id 反查该任务下所有专家的运行。
// taskID<=0 → 不绑定。
func (d *DB) CreateTaskConversation(agentKey, title string, taskID int64) (*Conversation, error) {
	return d.createConversation(agentKey, title, nil, taskID, 0, 0)
}

// CreateWebShellConversation 与 CreateConversation 相同，额外把会话绑到一条立足点会话
// （WebShell 页的「用 AI 对话操作」）。sessionID<=0 → 不绑定。
func (d *DB) CreateWebShellConversation(agentKey, title string, sessionID int64) (*Conversation, error) {
	return d.createConversation(agentKey, title, nil, 0, sessionID, 0)
}

// CreateC2Conversation 把会话绑到一条内置 C2 会话（C2 页的「用 AI 对话操作」）。
// sessionID<=0 → 不绑定。
func (d *DB) CreateC2Conversation(agentKey, title string, sessionID int64) (*Conversation, error) {
	return d.createConversation(agentKey, title, nil, 0, 0, sessionID)
}

func (d *DB) createConversation(agentKey, title string, llmProfileID *int64, taskID, webShellSessionID, c2SessionID int64) (*Conversation, error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Insert the child without a profile first. The new row is exclusively owned
	// by this transaction before it takes a profile lock, matching DeleteProfile's
	// child-row -> profile-row protocol. NULLIF(...) keeps unbound chats NULL.
	c, err := scanConv(tx.QueryRow(`
INSERT INTO conversations(agent_key, title, llm_profile_id, task_id, webshell_session_id, c2_session_id)
VALUES ($1, $2, NULL, NULLIF($3,0)::bigint, NULLIF($4,0)::bigint, NULLIF($5,0)::bigint)
RETURNING `+convCols, agentKey, title, taskID, webShellSessionID, c2SessionID))
	if err != nil {
		return nil, err
	}
	if err := lockLLMProfileForReference(tx, llmProfileID); err != nil {
		return nil, err
	}
	if llmProfileID != nil {
		c, err = scanConv(tx.QueryRow(`UPDATE conversations SET llm_profile_id=$2
WHERE id=$1 RETURNING `+convCols, c.ID, llmProfileID))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &c, nil
}

// UpdateConversationProfile sets (or clears) the LLM profile override for a conversation.
func (d *DB) UpdateConversationProfile(id int64, llmProfileID *int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var lockedID int64
	if err := tx.QueryRow(`SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
		if err == sql.ErrNoRows {
			// Preserve the previous UPDATE semantics: an unknown id is a no-op.
			return tx.Commit()
		}
		return err
	}
	if err := lockLLMProfileForReference(tx, llmProfileID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE conversations SET llm_profile_id=$2 WHERE id=$1`, id, llmProfileID); err != nil {
		return err
	}
	return tx.Commit()
}

// BackfillConversationTaskIDs fills historical conversations.task_id from
// trigger_runs, finding_checks, finding_retests, and finding-titled kb_curator
// rows so older agent-handled task conversations expose a task jump link.
// Safe to call idempotently on startup.
func (d *DB) BackfillConversationTaskIDs() error {
	stmts := []string{
		`UPDATE conversations c
		 SET task_id = tr.task_id
		 FROM (
		     SELECT DISTINCT ON (conversation_id) conversation_id, task_id
		     FROM trigger_runs
		     WHERE conversation_id IS NOT NULL AND task_id > 0
		     ORDER BY conversation_id, id DESC
		 ) tr
		 WHERE c.id = tr.conversation_id AND c.task_id IS NULL`,
		`UPDATE conversations c
		 SET task_id = f.task_id
		 FROM finding_checks fc
		 JOIN findings f ON f.id = fc.finding_id
		 WHERE fc.conversation_id = c.id AND c.task_id IS NULL AND f.task_id IS NOT NULL AND f.task_id > 0`,
		`UPDATE conversations c
		 SET task_id = f.task_id
		 FROM finding_retests fr
		 JOIN findings f ON f.id = fr.finding_id
		 WHERE fr.conversation_id = c.id AND c.task_id IS NULL AND f.task_id IS NOT NULL AND f.task_id > 0`,
		`UPDATE conversations c
		 SET task_id = f.task_id
		 FROM findings f
		 WHERE c.task_id IS NULL
		   AND c.title ~ 'finding#[0-9]+'
		   AND f.id = ((regexp_match(c.title, 'finding#([0-9]+)'))[1])::bigint
		   AND f.task_id IS NOT NULL AND f.task_id > 0`,
		`UPDATE conversations c
		 SET task_id = t.id
		 FROM tasks t
		 WHERE c.task_id IS NULL
		   AND c.title ~ 'task#[0-9]+'
		   AND t.id = ((regexp_match(c.title, 'task#([0-9]+)'))[1])::bigint`,
	}
	for _, stmt := range stmts {
		if _, err := d.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// ListConversations returns all threads, most-recently-updated first.
func (d *DB) ListConversations() ([]*Conversation, error) {
	rows, err := d.Query(`SELECT ` + convCols + ` FROM conversations
ORDER BY (pinned_at IS NOT NULL) DESC, pinned_at DESC NULLS LAST, updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Conversation{}
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// GetConversation returns one thread (nil, nil if absent).
func (d *DB) GetConversation(id int64) (*Conversation, error) {
	c, err := scanConv(d.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// UpdateConversation applies a partial title/pin mutation and returns the updated
// row. Pinning an already-pinned conversation preserves its original pin order.
func (d *DB) UpdateConversation(id int64, patch ConversationPatch) (*Conversation, error) {
	c, err := scanConv(d.QueryRow(`UPDATE conversations SET
	title = CASE WHEN $2::boolean THEN $3 ELSE title END,
	pinned_at = CASE
		WHEN $4::boolean IS NULL THEN pinned_at
		WHEN $4::boolean THEN COALESCE(pinned_at, now())
		ELSE NULL
	END
WHERE id=$1
RETURNING `+convCols, id, patch.Title != nil, patch.Title, patch.Pinned))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// RenameConversation sets a thread's title. Kept for automatic first-message
// titles and compatibility with existing callers.
func (d *DB) RenameConversation(id int64, title string) error {
	_, err := d.UpdateConversation(id, ConversationPatch{Title: &title})
	return err
}

// TouchConversation bumps updated_at so the thread floats to the top of the list.
func (d *DB) TouchConversation(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET updated_at=now() WHERE id=$1`, id)
	return err
}

// DeleteConversation removes a thread; its activities cascade via FK.
func (d *DB) DeleteConversation(id int64) error {
	_, err := d.Exec(`DELETE FROM conversations WHERE id=$1`, id)
	return err
}

// DeleteConversations removes existing threads in one statement and returns the
// ids that were actually present. Child activities and trigger runs cascade.
func (d *DB) DeleteConversations(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return []int64{}, nil
	}
	rows, err := d.Query(`DELETE FROM conversations WHERE id=ANY($1::bigint[]) RETURNING id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deleted := make([]int64, 0, len(ids))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

// AppendConvActivity records one step of a conversation (human message or an agent
// execution step) and returns its id. Mirrors ExplorationStore.AppendActivity but
// keyed by conversation_id. Reuses the Activity struct (NodeID is ignored here).
func (d *DB) AppendConvActivity(convID int64, a Activity) (int64, error) {
	var id int64
	err := d.QueryRow(`
INSERT INTO conversation_activities(conversation_id, worker, kind, tool, tool_use_id, is_error, summary, detail, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens)
VALUES ($1,NULLIF($2,''),NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),$6,NULLIF($7,''),NULLIF($8,''),$9,$10,$11,$12)
RETURNING id`, convID, utf8Clean(a.Worker), utf8Clean(a.Kind), utf8Clean(a.Tool), utf8Clean(a.ToolUseID), a.IsError,
		utf8Clean(a.Summary), utf8Clean(a.Detail), a.InputTokens, a.OutputTokens, a.CacheReadTokens, a.CacheWriteTokens).Scan(&id)
	return id, err
}

// ConvActivityList returns a conversation's steps after sinceID (exclusive) with
// the summary-only column set (detail is lazy-loaded via ConvActivityDetail).
func (d *DB) ConvActivityList(convID, sinceID int64, limit int) ([]Activity, int64, error) {
	if limit <= 0 {
		limit = 500
	}
	const cols = `id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens`
	rows, err := d.Query(`SELECT `+cols+`
FROM conversation_activities WHERE conversation_id=$1 AND id>$2 ORDER BY id LIMIT $3`, convID, sinceID, limit)
	if err != nil {
		return nil, sinceID, err
	}
	defer rows.Close()
	out := []Activity{}
	cursor := sinceID
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens); err != nil {
			return nil, sinceID, err
		}
		if a.ID > cursor {
			cursor = a.ID
		}
		out = append(out, a)
	}
	return out, cursor, rows.Err()
}

// ConvActivityPage returns one page for reverse (newest-first) pagination: up to
// `limit` steps ending before id `before` (exclusive; before<=0 = the latest
// page), returned in ASCENDING id order. hasMore reports whether still-older steps
// exist before the returned window, so the client can stop loading earlier history
// on scroll-up. Summary-only columns (detail is lazy-loaded via ConvActivityDetail).
func (d *DB) ConvActivityPage(convID, before int64, limit int) ([]Activity, bool, error) {
	if limit <= 0 {
		limit = 200
	}
	const cols = `id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens`
	// fetch one extra row to detect whether older history remains before this window.
	rows, err := d.Query(`SELECT `+cols+`
FROM conversation_activities
WHERE conversation_id=$1 AND ($2 <= 0 OR id < $2)
ORDER BY id DESC LIMIT $3`, convID, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens); err != nil {
			return nil, false, err
		}
		desc = append(desc, a)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	// reverse the newest-first window into ascending id order for display.
	out := make([]Activity, len(desc))
	for i, a := range desc {
		out[len(desc)-1-i] = a
	}
	return out, hasMore, nil
}

// ConvActivityDetail lazily returns the full detail blob for one step.
func (d *DB) ConvActivityDetail(convID, id int64) (string, error) {
	var s sql.NullString
	err := d.QueryRow(`SELECT detail FROM conversation_activities WHERE id=$1 AND conversation_id=$2`, id, convID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return s.String, err
}

// ---------------------------------------------------------------------------
// 被中断的对话轮次
//
// 老问题的根子是「跑没跑完」只存在内存里（s.chatBusy）。进程一被砍，这个信息
// 就没了，于是重启后没人知道那个会话还有一轮没跑完 —— 用户看到的就是会话停在
// 半句上，永远不会再有下文。触发式专家（kb_curator / verifier / retester）靠
// trigger_runs / finding_checks 的行状态兜住了，但**普通对话没有那样一张表**：
// 用户发一条消息、容器正好重启，这条对话就成了孤儿。
//
// 这里用 conversations 上的两个列把「一轮正在跑」持久化：
//   turn_started_at  非空 = 有争议：要么正在跑，要么被砍在半路
//   turn_attempts    连续被打断的次数，跑完一轮清零
// 启动时所有 turn_started_at 非空的会话都值得捡回来 —— 因为那时不可能真有人在跑。
// ---------------------------------------------------------------------------

// InterruptedTurn 是上一进程留下的一条跑了一半的会话。
type InterruptedTurn struct {
	ConvID   int64
	AgentKey string
	Attempts int
	// Msg 是那一轮的用户输入（最后一条 kind='user' 活动）。空表示连输入都没落库。
	Msg string
}

// MarkConversationTurnStart 在开跑前打标记。故意先落库再跑：进程被砍时
// 清标记的 defer 不会执行，这个残留值就是下一轮启动时的证据。
func (d *DB) MarkConversationTurnStart(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET turn_started_at=now() WHERE id=$1`, id)
	return err
}

// FinishConversationTurn 收尾并清标记。
//
// 计数只由续跑路径推进（BumpConversationTurnAttempt），这里**不**再加一 ——
// 否则「续跑前 +1、收尾时又 +1」会把一次中断算成两次，三次上限实际只撑两次。
// 正常跑完则清零：上限针对的是「连续被打断」，中间成功过一次就不该累计。
func (d *DB) FinishConversationTurn(id int64, ok bool) error {
	if ok {
		_, err := d.Exec(`UPDATE conversations SET turn_started_at=NULL, turn_attempts=0 WHERE id=$1`, id)
		return err
	}
	_, err := d.Exec(`UPDATE conversations SET turn_started_at=NULL WHERE id=$1`, id)
	return err
}

// BumpConversationTurnAttempt 在每次续跑之前计入一次，这样即使这次续跑又被砍断
// （defer 来不及跑），次数也在涨，不会无限重试。
func (d *DB) BumpConversationTurnAttempt(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET turn_attempts=turn_attempts+1 WHERE id=$1`, id)
	return err
}

// RollbackConversationTurnAttempt 退回一次续跑计数，用于「记了次数但会话忙 /
// 不存在，这一轮根本没跑起来」的情况，避免几次空转就把 3 次预算耗光。
func (d *DB) RollbackConversationTurnAttempt(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET turn_attempts=GREATEST(turn_attempts-1,0) WHERE id=$1`, id)
	return err
}

// ClearConversationTurn 只清标记不动计数：用于「没什么可续的」的会话，
// 免得它每次启动都被扫出来。
func (d *DB) ClearConversationTurn(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET turn_started_at=NULL WHERE id=$1`, id)
	return err
}

// InterruptedConversationTurns 取所有上一进程没跑完的会话。
//
// 续跑要带上一轮的输入，否则模型不知道要接着做什么；取最后一条 kind='user'
// 活动即可 —— 一轮对话就是「一条 user + N 条助手活动」，中途被打断时那条 user
// 仍是这一轮的输入。
func (d *DB) InterruptedConversationTurns() ([]InterruptedTurn, error) {
	rows, err := d.Query(`
SELECT c.id, c.agent_key, c.turn_attempts,
       coalesce((SELECT a.detail FROM conversation_activities a
                 WHERE a.conversation_id=c.id AND a.kind='user'
                 ORDER BY a.id DESC LIMIT 1), '')
FROM conversations c
WHERE c.turn_started_at IS NOT NULL
ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterruptedTurn
	for rows.Next() {
		var r InterruptedTurn
		if err := rows.Scan(&r.ConvID, &r.AgentKey, &r.Attempts, &r.Msg); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimedConversationIDs 返回已经有别的续跑机制在管的会话：未跑完的触发行、
// 活跃的验证/复测行。这些会被 resumeTriggerRuns / resumeFindingChecks 各自拉起，
// 通用续跑再碰一次就是同一轮跑两遍（双倍 token，且两条路径互相覆盖状态）。
func (d *DB) ClaimedConversationIDs() (map[int64]bool, error) {
	out := map[int64]bool{}
	rows, err := d.Query(`
SELECT conversation_id FROM trigger_runs
 WHERE state IN ('pending','running') AND conversation_id IS NOT NULL
UNION
SELECT conversation_id FROM finding_checks
 WHERE status IN ('pending','running') AND conversation_id IS NOT NULL
UNION
SELECT conversation_id FROM finding_retests
 WHERE status IN ('pending','running') AND conversation_id IS NOT NULL`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
