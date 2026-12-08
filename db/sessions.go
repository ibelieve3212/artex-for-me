// sessions.go 是立足点会话的落库层（schema.sql §J)。secret（连接参数 JSON)
// 用 AES-GCM 加密存储：密钥由 jwt.key 派生（SHA-256 域分离）,参照 server/auth.go
// 的密钥管理模式——master key 只存在于 keyDir/jwt.key,DB 里不落明文。
package db

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"time"
)

// SessionRecord 是 sessions 表的一行。Secret 在 Go 层是明文 JSON;Create 加密、
// Get/List 解密，密钥不出 SessionStore。
type SessionRecord struct {
	ID              int64           `json:"id"`
	Kind            string          `json:"kind"` // http_php/http_jsp/http_aspx/ssh/reverse(预留)
	HostAssetID     int64           `json:"host_asset_id,omitempty"`
	URL             string          `json:"url"`
	Secret          json.RawMessage `json:"secret"` // 明文 JSON;落库时加密
	Lang            string          `json:"lang"`
	Status          string          `json:"status"` // alive | dead
	CreatedByTask   int64           `json:"created_by_task,omitempty"`
	CreatedByIntent int64           `json:"created_by_intent,omitempty"`
	LastBeat        time.Time       `json:"last_beat"`
	CreatedAt       time.Time       `json:"created_at"`

	// WebShell 管理（人工登记，见 schema.sql §J 的明文列注释）：连接模型与展示字段，
	// 非密，列表可展示；口令仍在加密 secret 里（SessionStore 负责）。
	Name     string `json:"name,omitempty"`
	Remark   string `json:"remark,omitempty"`
	Method   string `json:"method,omitempty"`    // POST（默认）| GET
	CmdParam string `json:"cmd_param,omitempty"` // 非空 = 传统双字段马（pass + <cmd_param>）
	Encoding string `json:"encoding,omitempty"`  // auto | utf-8 | gbk | gb18030
	TargetOS string `json:"target_os,omitempty"` // linux | windows（人工指定）
}

const (
	SessionAlive = "alive"
	SessionDead  = "dead"

	// secretPrefix 标记密文格式版本：gcm1:<base64(nonce|ciphertext)>。
	secretPrefix = "gcm1:"
)

// SessionSecretKey 由 master key(jwt.key 内容）派生会话加密密钥：
// SHA-256 域分离，与 JWT 签名用途隔离。
func SessionSecretKey(master []byte) []byte {
	sum := sha256.Sum256(append([]byte("artex/sessions/v1\x00"), master...))
	return sum[:]
}

// SessionStore 是 sessions 表的访问层。key 为 32 字节 AES 密钥
// （经 SessionSecretKey 派生）;key 缺失时加解密直接报错（诚实失败，不落明文）。
type SessionStore struct {
	d   *DB
	key []byte
}

// NewSessionStore 构造访问层。masterKey 传 jwt.key 内容；内部自行派生。
func NewSessionStore(d *DB, masterKey []byte) *SessionStore {
	var key []byte
	if len(masterKey) > 0 {
		key = SessionSecretKey(masterKey)
	}
	return &SessionStore{d: d, key: key}
}

func (s *SessionStore) encrypt(plain []byte) (string, error) {
	if len(s.key) != 32 {
		return "", fmt.Errorf("会话加密密钥未初始化，拒绝明文落库")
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

func (s *SessionStore) decrypt(stored string) ([]byte, error) {
	if len(stored) == 0 {
		return nil, nil
	}
	if len(s.key) != 32 {
		return nil, fmt.Errorf("会话加密密钥未初始化，无法解密")
	}
	if !hasPrefix(stored, secretPrefix) {
		return nil, fmt.Errorf("未知 secret 格式（缺 gcm1: 前缀）,拒绝按明文读取")
	}
	raw, err := base64.StdEncoding.DecodeString(stored[len(secretPrefix):])
	if err != nil {
		return nil, fmt.Errorf("secret base64 解码失败: %w", err)
	}
	gcm, err := newGCM(s.key)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, fmt.Errorf("secret 密文过短")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("secret 解密失败（密钥不符或数据被篡改）: %w", err)
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

// nilIfZero 把 0 转成 NULL（可空外键列）。
func nilIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// Create 插入一条会话并返回主键。Secret 加密存储。
func (s *SessionStore) Create(ctx context.Context, rec *SessionRecord) (int64, error) {
	if rec.Kind == "" {
		return 0, fmt.Errorf("kind 必填")
	}
	enc, err := s.encrypt(rec.Secret)
	if err != nil {
		return 0, err
	}
	status := rec.Status
	if status == "" {
		status = SessionAlive
	}
	var id int64
	err = s.d.QueryRowContext(ctx, `
INSERT INTO sessions(kind, host_asset_id, url, secret, lang, status, created_by_task, created_by_intent,
                     name, remark, method, cmd_param, encoding, target_os)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING id`,
		rec.Kind, nilIfZero(rec.HostAssetID), rec.URL, enc, rec.Lang, status,
		nilIfZero(rec.CreatedByTask), nilIfZero(rec.CreatedByIntent),
		rec.Name, rec.Remark, methodOrDefault(rec.Method), rec.CmdParam,
		encodingOrDefault(rec.Encoding), rec.TargetOS).Scan(&id)
	return id, err
}

// Update 更新一条会话的可编辑字段（WebShell 管理页的编辑）：
// 展示字段（name/remark/url/lang/method/cmd_param/encoding/target_os）全量覆盖；
// rec.Secret 非空时重新加密写入（即用户改了口令/马型），为空表示保持原 secret 不动。
func (s *SessionStore) Update(ctx context.Context, rec *SessionRecord) error {
	if rec.ID <= 0 {
		return fmt.Errorf("id 必填")
	}
	if len(rec.Secret) == 0 {
		_, err := s.d.ExecContext(ctx, `
UPDATE sessions SET name=$2, remark=$3, url=$4, lang=$5, method=$6, cmd_param=$7, encoding=$8, target_os=$9, created_by_task=$10
WHERE id=$1`,
			rec.ID, rec.Name, rec.Remark, rec.URL, rec.Lang, methodOrDefault(rec.Method),
			rec.CmdParam, encodingOrDefault(rec.Encoding), rec.TargetOS, nilIfZero(rec.CreatedByTask))
		return err
	}
	enc, err := s.encrypt(rec.Secret)
	if err != nil {
		return err
	}
	_, err = s.d.ExecContext(ctx, `
UPDATE sessions SET name=$2, remark=$3, url=$4, lang=$5, method=$6, cmd_param=$7, encoding=$8, target_os=$9, created_by_task=$10, secret=$11
WHERE id=$1`,
		rec.ID, rec.Name, rec.Remark, rec.URL, rec.Lang, methodOrDefault(rec.Method),
		rec.CmdParam, encodingOrDefault(rec.Encoding), rec.TargetOS, nilIfZero(rec.CreatedByTask), enc)
	return err
}

// methodOrDefault / encodingOrDefault 把空值规范成默认，避免列表与驱动看到空串。
func methodOrDefault(v string) string {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "GET":
		return "GET"
	default:
		return "POST"
	}
}

func encodingOrDefault(v string) string {
	if strings.TrimSpace(v) == "" {
		return "auto"
	}
	return strings.ToLower(strings.TrimSpace(v))
}

const sessionCols = `id, kind, COALESCE(host_asset_id,0), url, secret, lang, status,
	COALESCE(created_by_task,0), COALESCE(created_by_intent,0), last_beat, created_at,
	name, remark, method, cmd_param, encoding, target_os`

func (s *SessionStore) scan(row interface{ Scan(...any) error }) (*SessionRecord, error) {
	var r SessionRecord
	var enc string
	if err := row.Scan(&r.ID, &r.Kind, &r.HostAssetID, &r.URL, &enc, &r.Lang, &r.Status,
		&r.CreatedByTask, &r.CreatedByIntent, &r.LastBeat, &r.CreatedAt,
		&r.Name, &r.Remark, &r.Method, &r.CmdParam, &r.Encoding, &r.TargetOS); err != nil {
		return nil, err
	}
	plain, err := s.decrypt(enc)
	if err != nil {
		return nil, fmt.Errorf("session %d: %w", r.ID, err)
	}
	r.Secret = plain
	return &r, nil
}

// Get 取一条（含解密 secret);不存在返回 (nil, nil)。
func (s *SessionStore) Get(ctx context.Context, id int64) (*SessionRecord, error) {
	r, err := s.scan(s.d.QueryRowContext(ctx,
		`SELECT `+sessionCols+` FROM sessions WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// HasAliveForTask 报告该任务是否登记过存活会话（立足点）。
//
// 刻意做成一条 EXISTS 而不是「List 完再遍历」：List 会把每行的 secret 解密，
// 任何一行密钥被换过就整批报错。对「本任务有没有立足点」这种布尔问题来说，
// 一条坏行或一个已死的会话不该把整个判定拖下水 —— 而它拖下水的代价是内网期
// 纪律段落永久不生效，且完全静默。
func (s *SessionStore) HasAliveForTask(ctx context.Context, taskID int64) (bool, error) {
	if taskID <= 0 {
		return false, nil
	}
	var ok bool
	err := s.d.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sessions WHERE status=$1 AND created_by_task=$2)`,
		SessionAlive, taskID).Scan(&ok)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// List 取全部（按 id 升序）;status 非空时按状态过滤。
func (s *SessionStore) List(ctx context.Context, status string) ([]*SessionRecord, error) {
	query := `SELECT ` + sessionCols + ` FROM sessions`
	args := []any{}
	if status != "" {
		query += ` WHERE status=$1`
		args = append(args, status)
	}
	query += ` ORDER BY id`
	rows, err := s.d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SessionRecord{}
	skipped := 0
	for rows.Next() {
		r, err := s.scan(rows)
		if err != nil {
			// 单行解不开（主密钥轮换过、密文被截断）不该把整批列表拖下水：
			// 表现会是 list_sessions 全废、所有任务同时看不见自己的马，而真正
			// 的原因只是历史里一条坏行。跳过并记账，最后用一条日志点明有几条。
			skipped++
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if skipped > 0 {
		// 不静默：跳过意味着这些会话对模型不可见，运维必须知道是密钥问题。
		log.Printf("[session] %d 条会话 secret 解不开已跳过（主密钥换过？）—— 这些马当前不可用，需重新登记", skipped)
	}
	return out, nil
}

// UpdateStatus 更新 alive/dead 状态。
func (s *SessionStore) UpdateStatus(ctx context.Context, id int64, status string) error {
	if status != SessionAlive && status != SessionDead {
		return fmt.Errorf("非法会话状态 %q（alive|dead)", status)
	}
	_, err := s.d.ExecContext(ctx, `UPDATE sessions SET status=$2 WHERE id=$1`, id, status)
	return err
}

// Touch 刷新 last_beat（每次使用会话时调用）。
func (s *SessionStore) Touch(ctx context.Context, id int64) {
	_, _ = s.d.ExecContext(ctx, `UPDATE sessions SET last_beat=now() WHERE id=$1`, id)
}

// SetHostAsset 回填 webshell 关联的 endpoint 资产 id。
func (s *SessionStore) SetHostAsset(ctx context.Context, id, assetID int64) {
	_, _ = s.d.ExecContext(ctx, `UPDATE sessions SET host_asset_id=$2 WHERE id=$1`, id, assetID)
}

// Delete 删除一条。
func (s *SessionStore) Delete(ctx context.Context, id int64) error {
	_, err := s.d.ExecContext(ctx, `DELETE FROM sessions WHERE id=$1`, id)
	return err
}
