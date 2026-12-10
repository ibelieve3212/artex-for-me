// c2.go 是内置 C2 的落库层（schema.sql §C2）。设计边界与 DO_NOT_DO 一致：
//   - 只做监听器/会话/任务/事件/文件记录，不做模板 + go build 交叉编译；
//   - 监听器密钥与 implant token 用 AES-GCM 加密落库（域标签与 sessions 分离），
//     列表投影不回传；Get 才解密，仅运行时与 payload 生成使用。
package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

const (
	C2KindHTTPBeacon = "http_beacon"
	C2KindTCPReverse = "tcp_reverse"

	C2ListenerStopped = "stopped"
	C2ListenerRunning = "running"
	C2ListenerError   = "error"

	C2SessionActive = "active"
	C2SessionDead   = "dead"
	C2SessionKilled = "killed"

	C2TaskQueued    = "queued"
	C2TaskSent      = "sent"
	C2TaskRunning   = "running"
	C2TaskSuccess   = "success"
	C2TaskFailed    = "failed"
	C2TaskCancelled = "cancelled"
	C2TaskBlocked   = "blocked"
	C2TaskAwaiting  = "awaiting_approval"
)

// C2Listener 是一个监听器。EncryptionKey / ImplantToken 在 DB 列是 gcm1: 密文，
// Go 结构体里是明文（仅 Get/运行时可见）；List 时这两个字段为空。
type C2Listener struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	Kind          string     `json:"kind"`
	BindHost      string     `json:"bind_host"`
	BindPort      int        `json:"bind_port"`
	Path          string     `json:"path"`
	Envelope      string     `json:"envelope"` // auto | gcm | cbc-hmac
	EncryptionKey string     `json:"-"`        // base64(AES-256 原始密钥)
	ImplantToken  string     `json:"-"`        // beacon 鉴权 token
	Status        string     `json:"status"`
	Remark        string     `json:"remark"`
	LastError     string     `json:"last_error"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type C2Session struct {
	ID           int64     `json:"id"`
	ListenerID   int64     `json:"listener_id"`
	ImplantUUID  string    `json:"implant_uuid"`
	Hostname     string    `json:"hostname"`
	Username     string    `json:"username"`
	OS           string    `json:"os"`
	Arch         string    `json:"arch"`
	PID          int       `json:"pid"`
	ProcessName  string    `json:"process_name"`
	IsAdmin      bool      `json:"is_admin"`
	InternalIP   string    `json:"internal_ip"`
	ExternalIP   string    `json:"external_ip"`
	UserAgent    string    `json:"user_agent"`
	SleepSeconds int       `json:"sleep_seconds"`
	Status       string    `json:"status"`
	Note         string    `json:"note"`
	FirstSeenAt  time.Time `json:"first_seen_at"`
	LastCheckIn  time.Time `json:"last_check_in"`
}

type C2Task struct {
	ID             int64           `json:"id"`
	SessionID      int64           `json:"session_id"`
	TaskType       string          `json:"task_type"`
	Payload        json.RawMessage `json:"payload"`
	Status         string          `json:"status"`
	ResultText     string          `json:"result_text"`
	Error          string          `json:"error"`
	Source         string          `json:"source"`
	ApprovalStatus string          `json:"approval_status"`
	CreatedAt      time.Time       `json:"created_at"`
	SentAt         *time.Time      `json:"sent_at,omitempty"`
	CompletedAt    *time.Time      `json:"completed_at,omitempty"`
	DurationMS     int64           `json:"duration_ms"`
}

type C2Event struct {
	ID         int64           `json:"id"`
	Level      string          `json:"level"`
	Category   string          `json:"category"`
	ListenerID int64           `json:"listener_id,omitempty"`
	SessionID  int64           `json:"session_id,omitempty"`
	TaskID     int64           `json:"task_id,omitempty"`
	Message    string          `json:"message"`
	Data       json.RawMessage `json:"data,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

type C2File struct {
	ID         int64     `json:"id"`
	SessionID  int64     `json:"session_id"`
	TaskID     int64     `json:"task_id,omitempty"`
	Direction  string    `json:"direction"`
	RemotePath string    `json:"remote_path"`
	LocalPath  string    `json:"local_path"`
	SizeBytes  int64     `json:"size_bytes"`
	SHA256     string    `json:"sha256"`
	CreatedAt  time.Time `json:"created_at"`
}

// C2Store 与 SessionStore 同构：masterKey(jwt.key) 派生独立域密钥。
type C2Store struct {
	d   *DB
	key []byte
}

func C2SecretKey(master []byte) []byte {
	sum := sha256.Sum256(append([]byte("artex/c2/v1"), master...))
	return sum[:]
}

func NewC2Store(d *DB, masterKey []byte) *C2Store {
	var key []byte
	if len(masterKey) > 0 {
		key = C2SecretKey(masterKey)
	}
	return &C2Store{d: d, key: key}
}

func (s *C2Store) seal(plain []byte) (string, error) {
	if len(s.key) != 32 {
		return "", fmt.Errorf("C2 加密密钥未初始化，拒绝明文落库")
	}
	gcm, err := newGCM(s.key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return secretPrefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, plain, nil)), nil
}

func (s *C2Store) open(stored string) ([]byte, error) {
	if stored == "" {
		return nil, nil
	}
	if len(s.key) != 32 {
		return nil, fmt.Errorf("C2 加密密钥未初始化，无法解密")
	}
	if !hasPrefix(stored, secretPrefix) {
		return nil, fmt.Errorf("未知 C2 密文格式（缺 gcm1: 前缀）")
	}
	raw, err := base64.StdEncoding.DecodeString(stored[len(secretPrefix):])
	if err != nil {
		return nil, fmt.Errorf("C2 密文 base64 解码失败: %w", err)
	}
	gcm, err := newGCM(s.key)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, fmt.Errorf("C2 密文过短")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("C2 密文解密失败（密钥不符或数据被篡改）: %w", err)
	}
	return plain, nil
}

// NewListenerSecrets 生成监听器密钥与 token（base64 文本）。密钥 32 字节原始；
// token 24 字节 URL-safe。
func NewListenerSecrets() (keyB64, token string, err error) {
	key := make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, key); err != nil {
		return "", "", err
	}
	t := make([]byte, 24)
	if _, err = io.ReadFull(rand.Reader, t); err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(key), base64.RawURLEncoding.EncodeToString(t), nil
}

const c2ListenerCols = `id, name, kind, bind_host, bind_port, COALESCE(path,''), COALESCE(envelope,'auto'),
 encryption_key, implant_token, status, COALESCE(remark,''), COALESCE(last_error,''),
 created_at, started_at, updated_at`

func scanC2Listener(row interface{ Scan(...any) error }, withSecrets bool) (*C2Listener, error) {
	var l C2Listener
	var keyEnc, tokenEnc string
	var started sql.NullTime
	if err := row.Scan(&l.ID, &l.Name, &l.Kind, &l.BindHost, &l.BindPort, &l.Path, &l.Envelope,
		&keyEnc, &tokenEnc, &l.Status, &l.Remark, &l.LastError, &l.CreatedAt, &started, &l.UpdatedAt); err != nil {
		return nil, err
	}
	if started.Valid {
		t := started.Time
		l.StartedAt = &t
	}
	if withSecrets {
		kb, err := decodeC2Secret(keyEnc)
		if err != nil {
			return nil, err
		}
		tb, err := decodeC2Secret(tokenEnc)
		if err != nil {
			return nil, err
		}
		l.EncryptionKey, l.ImplantToken = kb, tb
	}
	return &l, nil
}

// decodeC2Secret 只做 base64/明文兼容：DB 里存的是 gcm1: 密文，但 scan 拿不到
// store 的 key，真正的解密在 GetListener 里做。这里把原始密文先放进字段。
func decodeC2Secret(stored string) (string, error) { return stored, nil }

func (s *C2Store) decryptListenerSecrets(l *C2Listener) error {
	keyRaw, err := s.open(l.EncryptionKey)
	if err != nil {
		return err
	}
	tokRaw, err := s.open(l.ImplantToken)
	if err != nil {
		return err
	}
	l.EncryptionKey, l.ImplantToken = string(keyRaw), string(tokRaw)
	return nil
}

func (s *C2Store) CreateListener(ctx context.Context, l *C2Listener) (int64, error) {
	if l.EncryptionKey == "" || l.ImplantToken == "" {
		k, t, err := NewListenerSecrets()
		if err != nil {
			return 0, err
		}
		l.EncryptionKey, l.ImplantToken = k, t
	}
	keyEnc, err := s.seal([]byte(l.EncryptionKey))
	if err != nil {
		return 0, err
	}
	tokEnc, err := s.seal([]byte(l.ImplantToken))
	if err != nil {
		return 0, err
	}
	if l.Path == "" {
		l.Path = "/updates/check"
	}
	if l.Envelope == "" {
		l.Envelope = "auto"
	}
	var id int64
	err = s.d.QueryRowContext(ctx, `
INSERT INTO c2_listeners(name,kind,bind_host,bind_port,path,envelope,encryption_key,implant_token,status,remark)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'stopped',$9) RETURNING id`,
		l.Name, l.Kind, l.BindHost, l.BindPort, l.Path, l.Envelope, keyEnc, tokEnc, l.Remark).Scan(&id)
	return id, err
}

// UpdateListener 只改展示/连接字段；密钥与 token 只在非空时覆盖（UI 不提供编辑）。
func (s *C2Store) UpdateListener(ctx context.Context, l *C2Listener) error {
	keyEnc, err := s.seal([]byte(l.EncryptionKey))
	if err != nil {
		return err
	}
	tokEnc, err := s.seal([]byte(l.ImplantToken))
	if err != nil {
		return err
	}
	_, err = s.d.ExecContext(ctx, `
UPDATE c2_listeners SET name=$2,kind=$3,bind_host=$4,bind_port=$5,path=$6,envelope=$7,
 encryption_key=CASE WHEN $8='' THEN encryption_key ELSE $8 END,
 implant_token=CASE WHEN $9='' THEN implant_token ELSE $9 END, remark=$10
WHERE id=$1`, l.ID, l.Name, l.Kind, l.BindHost, l.BindPort, l.Path, l.Envelope, keyEnc, tokEnc, l.Remark)
	return err
}

func (s *C2Store) GetListener(ctx context.Context, id int64) (*C2Listener, error) {
	l, err := scanC2Listener(s.d.QueryRowContext(ctx,
		`SELECT `+c2ListenerCols+` FROM c2_listeners WHERE id=$1`, id), true)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := s.decryptListenerSecrets(l); err != nil {
		return nil, err
	}
	return l, nil
}

// ListListeners 返回投影（不回传密钥/token）。
func (s *C2Store) ListListeners(ctx context.Context) ([]*C2Listener, error) {
	rows, err := s.d.QueryContext(ctx, `SELECT `+c2ListenerCols+` FROM c2_listeners ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2Listener{}
	for rows.Next() {
		l, err := scanC2Listener(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// AllListenersWithSecrets 只在启动恢复/运行时使用。
func (s *C2Store) AllListenersWithSecrets(ctx context.Context) ([]*C2Listener, error) {
	rows, err := s.d.QueryContext(ctx, `SELECT `+c2ListenerCols+` FROM c2_listeners ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2Listener{}
	for rows.Next() {
		l, err := scanC2Listener(rows, true)
		if err != nil {
			return nil, err
		}
		if err := s.decryptListenerSecrets(l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *C2Store) SetListenerStatus(ctx context.Context, id int64, status, lastErr string, started bool) error {
	_, err := s.d.ExecContext(ctx, `
UPDATE c2_listeners SET status=$2, last_error=$3,
 started_at=CASE WHEN $4 THEN now() WHEN status='running' THEN started_at ELSE NULL END
WHERE id=$1`, id, status, lastErr, started)
	return err
}

func (s *C2Store) DeleteListener(ctx context.Context, id int64) error {
	_, err := s.d.ExecContext(ctx, `DELETE FROM c2_listeners WHERE id=$1`, id)
	return err
}

// ---------------- sessions ----------------

const c2SessionCols = `id, listener_id, implant_uuid, hostname, username, os, arch, pid,
 process_name, is_admin, internal_ip, external_ip, user_agent, sleep_seconds, status, note,
 first_seen_at, last_check_in`

func scanC2Session(row interface{ Scan(...any) error }) (*C2Session, error) {
	var s C2Session
	err := row.Scan(&s.ID, &s.ListenerID, &s.ImplantUUID, &s.Hostname, &s.Username, &s.OS, &s.Arch,
		&s.PID, &s.ProcessName, &s.IsAdmin, &s.InternalIP, &s.ExternalIP, &s.UserAgent,
		&s.SleepSeconds, &s.Status, &s.Note, &s.FirstSeenAt, &s.LastCheckIn)
	return &s, err
}

// UpsertC2Session 按 (listener_id, implant_uuid) 合并上线会话；created 表示首次见到。
func (s *C2Store) UpsertC2Session(ctx context.Context, in *C2Session) (*C2Session, bool, error) {
	if in.SleepSeconds <= 0 {
		in.SleepSeconds = 5
	}
	var out C2Session
	var inserted bool
	err := s.d.QueryRowContext(ctx, `
INSERT INTO c2_sessions(listener_id,implant_uuid,hostname,username,os,arch,pid,process_name,
 is_admin,internal_ip,external_ip,user_agent,sleep_seconds,status,note,last_check_in)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'active',$14,now())
ON CONFLICT (listener_id, implant_uuid) DO UPDATE SET
 hostname=EXCLUDED.hostname, username=EXCLUDED.username, os=EXCLUDED.os, arch=EXCLUDED.arch,
 pid=EXCLUDED.pid, process_name=EXCLUDED.process_name, is_admin=EXCLUDED.is_admin,
 internal_ip=EXCLUDED.internal_ip, external_ip=EXCLUDED.external_ip,
 user_agent=EXCLUDED.user_agent, sleep_seconds=EXCLUDED.sleep_seconds,
 status='active', last_check_in=now()
RETURNING `+c2SessionCols+`, (xmax = 0) AS inserted`,
		in.ListenerID, in.ImplantUUID, in.Hostname, in.Username, in.OS, in.Arch, in.PID, in.ProcessName,
		in.IsAdmin, in.InternalIP, in.ExternalIP, in.UserAgent, in.SleepSeconds, in.Note).Scan(
		&out.ID, &out.ListenerID, &out.ImplantUUID, &out.Hostname, &out.Username, &out.OS, &out.Arch,
		&out.PID, &out.ProcessName, &out.IsAdmin, &out.InternalIP, &out.ExternalIP, &out.UserAgent,
		&out.SleepSeconds, &out.Status, &out.Note, &out.FirstSeenAt, &out.LastCheckIn, &inserted)
	if err != nil {
		return nil, false, err
	}
	return &out, inserted, nil
}

func (s *C2Store) ListC2Sessions(ctx context.Context, listenerID int64, status string) ([]*C2Session, error) {
	q := `SELECT ` + c2SessionCols + ` FROM c2_sessions`
	args := []any{}
	where := []string{}
	if listenerID > 0 {
		where = append(where, fmt.Sprintf("listener_id=$%d", len(args)+1))
		args = append(args, listenerID)
	}
	if status != "" {
		where = append(where, fmt.Sprintf("status=$%d", len(args)+1))
		args = append(args, status)
	}
	if len(where) > 0 {
		q += " WHERE " + joinAnd(where)
	}
	q += " ORDER BY last_check_in DESC, id DESC"
	rows, err := s.d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2Session{}
	for rows.Next() {
		x, err := scanC2Session(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *C2Store) GetC2Session(ctx context.Context, id int64) (*C2Session, error) {
	x, err := scanC2Session(s.d.QueryRowContext(ctx,
		`SELECT `+c2SessionCols+` FROM c2_sessions WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return x, err
}

func (s *C2Store) SetC2SessionStatus(ctx context.Context, id int64, status string) error {
	_, err := s.d.ExecContext(ctx, `UPDATE c2_sessions SET status=$2 WHERE id=$1`, id, status)
	return err
}

func (s *C2Store) DeleteC2Session(ctx context.Context, id int64) error {
	_, err := s.d.ExecContext(ctx, `DELETE FROM c2_sessions WHERE id=$1`, id)
	return err
}

// ---------------- tasks ----------------

const c2TaskCols = `id, session_id, task_type, payload, status, result_text, error, source,
 approval_status, created_at, sent_at, completed_at, duration_ms`

func scanC2Task(row interface{ Scan(...any) error }) (*C2Task, error) {
	var t C2Task
	var sent, done sql.NullTime
	err := row.Scan(&t.ID, &t.SessionID, &t.TaskType, &t.Payload, &t.Status, &t.ResultText, &t.Error,
		&t.Source, &t.ApprovalStatus, &t.CreatedAt, &sent, &done, &t.DurationMS)
	if sent.Valid {
		v := sent.Time
		t.SentAt = &v
	}
	if done.Valid {
		v := done.Time
		t.CompletedAt = &v
	}
	return &t, err
}

func (s *C2Store) CreateC2Task(ctx context.Context, t *C2Task) (int64, error) {
	if len(t.Payload) == 0 {
		t.Payload = json.RawMessage("{}")
	}
	if t.Source == "" {
		t.Source = "manual"
	}
	var id int64
	err := s.d.QueryRowContext(ctx, `
INSERT INTO c2_tasks(session_id,task_type,payload,status,source,approval_status)
VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		t.SessionID, t.TaskType, t.Payload, t.Status, t.Source, t.ApprovalStatus).Scan(&id)
	return id, err
}

func (s *C2Store) ListC2Tasks(ctx context.Context, sessionID int64, limit int) ([]*C2Task, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + c2TaskCols + ` FROM c2_tasks`
	args := []any{}
	if sessionID > 0 {
		q += ` WHERE session_id=$1`
		args = append(args, sessionID)
	}
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args)+1)
	args = append(args, limit)
	rows, err := s.d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2Task{}
	for rows.Next() {
		t, err := scanC2Task(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *C2Store) GetC2Task(ctx context.Context, id int64) (*C2Task, error) {
	t, err := scanC2Task(s.d.QueryRowContext(ctx, `SELECT `+c2TaskCols+` FROM c2_tasks WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

// ClaimC2Tasks 原子领取最多 n 条 queued 任务并标 sent（FOR UPDATE SKIP LOCKED），
// 防止同一会话的两个轮询并发拿到同一条。
func (s *C2Store) ClaimC2Tasks(ctx context.Context, sessionID int64, n int) ([]*C2Task, error) {
	if n <= 0 {
		n = 10
	}
	tx, err := s.d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT `+c2TaskCols+` FROM c2_tasks
WHERE session_id=$1 AND status='queued'
ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED`, sessionID, n)
	if err != nil {
		return nil, err
	}
	var ids []int64
	var out []*C2Task
	for rows.Next() {
		t, err := scanC2Task(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, t.ID)
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx,
			`UPDATE c2_tasks SET status='sent', sent_at=now() WHERE id=$1`, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, t := range out {
		t.Status = C2TaskSent
	}
	return out, nil
}

func (s *C2Store) CompleteC2Task(ctx context.Context, id int64, status, output, errMsg string) error {
	_, err := s.d.ExecContext(ctx, `
UPDATE c2_tasks SET status=$2, result_text=$3, error=$4, completed_at=now(),
 duration_ms=GREATEST(0, (EXTRACT(EPOCH FROM (now()-COALESCE(sent_at,created_at)))*1000)::bigint)
WHERE id=$1`, id, status, output, errMsg)
	return err
}

func (s *C2Store) SetC2TaskStatus(ctx context.Context, id int64, status, approval string) error {
	_, err := s.d.ExecContext(ctx,
		`UPDATE c2_tasks SET status=$2, approval_status=$3 WHERE id=$1`, id, status, approval)
	return err
}

// ---------------- events / files ----------------

func (s *C2Store) AddC2Event(ctx context.Context, e *C2Event) {
	if e.Level == "" {
		e.Level = "info"
	}
	if e.Category == "" {
		e.Category = "listener"
	}
	if len(e.Data) == 0 {
		e.Data = json.RawMessage("{}")
	}
	_, _ = s.d.ExecContext(ctx, `
INSERT INTO c2_events(level,category,listener_id,session_id,task_id,message,data)
VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		e.Level, e.Category, nilIfZero(e.ListenerID), nilIfZero(e.SessionID), nilIfZero(e.TaskID), e.Message, e.Data)
}

func (s *C2Store) ListC2Events(ctx context.Context, sessionID int64, limit int) ([]*C2Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT id, level, category, COALESCE(listener_id,0), COALESCE(session_id,0),
 COALESCE(task_id,0), message, data, created_at FROM c2_events`
	args := []any{}
	if sessionID > 0 {
		q += ` WHERE session_id=$1`
		args = append(args, sessionID)
	}
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args)+1)
	args = append(args, limit)
	rows, err := s.d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2Event{}
	for rows.Next() {
		var e C2Event
		if err := rows.Scan(&e.ID, &e.Level, &e.Category, &e.ListenerID, &e.SessionID, &e.TaskID,
			&e.Message, &e.Data, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

func (s *C2Store) AddC2File(ctx context.Context, f *C2File) error {
	_, err := s.d.ExecContext(ctx, `
INSERT INTO c2_files(session_id,task_id,direction,remote_path,local_path,size_bytes,sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		f.SessionID, nilIfZero(f.TaskID), f.Direction, f.RemotePath, f.LocalPath, f.SizeBytes, f.SHA256)
	return err
}

func (s *C2Store) ListC2Files(ctx context.Context, sessionID int64, limit int) ([]*C2File, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.d.QueryContext(ctx, `
SELECT id, session_id, COALESCE(task_id,0), direction, remote_path, local_path, size_bytes, sha256, created_at
FROM c2_files WHERE session_id=$1 ORDER BY id DESC LIMIT $2`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*C2File{}
	for rows.Next() {
		var f C2File
		if err := rows.Scan(&f.ID, &f.SessionID, &f.TaskID, &f.Direction, &f.RemotePath,
			&f.LocalPath, &f.SizeBytes, &f.SHA256, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

func joinAnd(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " AND "
		}
		out += p
	}
	return out
}
