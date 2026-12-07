package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Autumn-27/artex/goaltext"
)

// 破甲模式的持久化层：预设、拒答样本、词表扩展。
//
// 三张表都不进 schema.sql，而是在服务启动后用 EnsureArmorTables 单独建：
// 它们是可选的运营侧数据，缺表不影响主流程（feature 退化为内置词表 + 无预设）。
// 建表语句全部 IF NOT EXISTS，幂等，每次启动跑一遍也不会重建。

// ErrArmorPresetNotFound 表示预设 id 不存在（与 sql.ErrNoRows 区分开：
// 后者可能来自任何查询，前端要按 404 还是 500 处理取决于来源）。
var ErrArmorPresetNotFound = errors.New("armor preset not found")

// ArmorPreset 是一条破甲预设。列表接口不回正文（Text 为空），
// 只有取单条和编辑时才带正文 —— 避免把大段文本塞进列表页。
type ArmorPreset struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Text      string    `json:"text,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RefusalSampleRow 是一条拒答样本。
type RefusalSampleRow struct {
	ID        int64     `json:"id"`
	TextHead  string    `json:"text_head"`
	Hits      []string  `json:"hits"`
	Rounds    int       `json:"rounds"`
	Model     string    `json:"model"`
	AgentKey  string    `json:"agent_key"`
	CreatedAt time.Time `json:"created_at"`
}

const armorTablesDDL = `
CREATE TABLE IF NOT EXISTS armor_presets (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    text       TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS refusal_samples (
    id         BIGSERIAL PRIMARY KEY,
    text_head  TEXT NOT NULL,
    hits       TEXT[] NOT NULL DEFAULT '{}',
    rounds     INTEGER NOT NULL DEFAULT 0,
    model      TEXT NOT NULL DEFAULT '',
    agent_key  TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_refusal_samples_created ON refusal_samples(created_at DESC);

CREATE TABLE IF NOT EXISTS goaltext_rules (
    id         BIGSERIAL PRIMARY KEY,
    from_text  TEXT NOT NULL UNIQUE,
    to_text    TEXT NOT NULL,
    note       TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// EnsureArmorTables 幂等地把破甲相关表建好。
func (d *DB) EnsureArmorTables() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := d.ExecContext(ctx, armorTablesDDL)
	return err
}

// ── 预设 ──

func (d *DB) ListArmorPresets() ([]ArmorPreset, error) {
	rows, err := d.Query(`SELECT id, name, updated_at FROM armor_presets ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ArmorPreset{}
	for rows.Next() {
		var p ArmorPreset
		if err := rows.Scan(&p.ID, &p.Name, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (d *DB) GetArmorPreset(id int64) (ArmorPreset, error) {
	var p ArmorPreset
	err := d.QueryRow(`SELECT id, name, text, updated_at FROM armor_presets WHERE id=$1`, id).
		Scan(&p.ID, &p.Name, &p.Text, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrArmorPresetNotFound
	}
	return p, err
}

// UpsertArmorPreset 按名称新增或覆盖预设。
func (d *DB) UpsertArmorPreset(name, text string) (ArmorPreset, error) {
	var p ArmorPreset
	err := d.QueryRow(`
INSERT INTO armor_presets(name, text) VALUES($1,$2)
ON CONFLICT (name) DO UPDATE SET text=EXCLUDED.text, updated_at=now()
RETURNING id, name, updated_at`, name, text).
		Scan(&p.ID, &p.Name, &p.UpdatedAt)
	return p, err
}

func (d *DB) UpdateArmorPreset(id int64, name, text string) (ArmorPreset, error) {
	var p ArmorPreset
	err := d.QueryRow(`
UPDATE armor_presets SET name=$2, text=$3, updated_at=now() WHERE id=$1
RETURNING id, name, text, updated_at`, id, name, text).
		Scan(&p.ID, &p.Name, &p.Text, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrArmorPresetNotFound
	}
	return p, err
}

func (d *DB) DeleteArmorPreset(id int64) error {
	_, err := d.Exec(`DELETE FROM armor_presets WHERE id=$1`, id)
	return err
}

// ── 拒答样本 ──

func (d *DB) InsertRefusalSample(textHead string, hits []string, rounds int, model, agentKey string) error {
	if hits == nil {
		hits = []string{}
	}
	_, err := d.Exec(`
INSERT INTO refusal_samples(text_head, hits, rounds, model, agent_key) VALUES($1,$2,$3,$4,$5)`,
		textHead, hits, rounds, model, agentKey)
	return err
}

func (d *DB) ListRefusalSamples(limit int) ([]RefusalSampleRow, error) {
	// hits 是 TEXT[]。database/sql + pgx 的 stdlib 把数组当字符串给出来，
	// 直接扫进 []string 会报 unsupported Scan，而且只有表里有行时才触发
	// （空结果集根本不会调 Scan），所以这个错一直藏着，直到库里真的攒下样本
	// 才炸出来。按本仓库既有约定（见 assetSelectCols）改成 array_to_json 取
	// 文本再反序列化，不依赖驱动的数组实现。
	rows, err := d.Query(`
SELECT id, text_head, array_to_json(hits)::text, rounds, model, agent_key, created_at
FROM refusal_samples ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RefusalSampleRow{}
	for rows.Next() {
		var (
			r      RefusalSampleRow
			hitsJS string
		)
		if err := rows.Scan(&r.ID, &r.TextHead, &hitsJS, &r.Rounds, &r.Model, &r.AgentKey, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Hits = []string{}
		if hitsJS != "" && hitsJS != "null" {
			if err := json.Unmarshal([]byte(hitsJS), &r.Hits); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) CountRefusalSamplesToday() (int, error) {
	var n int
	err := d.QueryRow(`SELECT count(*) FROM refusal_samples WHERE created_at >= date_trunc('day', now())`).Scan(&n)
	return n, err
}

// ── 词表扩展 ──

// ListGoaltextRules 读出运营添加的改写规则。
func (d *DB) ListGoaltextRules() ([]goaltext.Rule, error) {
	rows, err := d.Query(`SELECT from_text, to_text, note FROM goaltext_rules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []goaltext.Rule{}
	for rows.Next() {
		var r goaltext.Rule
		if err := rows.Scan(&r.From, &r.To, &r.Note); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertGoaltextRule 新增/覆盖一条扩展规则（按 from 去重）。
func (d *DB) UpsertGoaltextRule(from, to, note string) error {
	_, err := d.Exec(`
INSERT INTO goaltext_rules(from_text, to_text, note) VALUES($1,$2,$3)
ON CONFLICT (from_text) DO UPDATE SET to_text=EXCLUDED.to_text, note=EXCLUDED.note, updated_at=now()`,
		from, to, note)
	return err
}

func (d *DB) DeleteGoaltextRule(from string) error {
	_, err := d.Exec(`DELETE FROM goaltext_rules WHERE from_text=$1`, from)
	return err
}
