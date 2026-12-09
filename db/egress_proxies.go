package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// EgressProxy 是一个候选出口。url 为空表示"直连"（不使用代理）。
//
// 与 settings.global_proxy 的分工：那张 key 存的是"当前生效的地址"，
// 这张表存的是"可以选哪些"。切换出口 = 把某个 url 写回 global_proxy。
type EgressProxy struct {
	ID        int64     `json:"id,string"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Note      string    `json:"note"`
	Enabled   bool      `json:"enabled"`
	SortOrder int       `json:"sort_order"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MaxEgressProxies 是出口数量的上限。够用且防止误操作灌进来几百条。
const MaxEgressProxies = 50

// MaxEgressNameRunes / MaxEgressNoteRunes 是名字与备注的长度上限。
const (
	MaxEgressNameRunes = 60
	MaxEgressNoteRunes = 300
)

const egressProxyCols = `id, name, coalesce(url,''), coalesce(note,''), enabled, coalesce(sort_order,0), created_at, updated_at`

// ListEgressProxies 按 sort_order, id 返回全部出口。
func (d *DB) ListEgressProxies() ([]EgressProxy, error) {
	rows, err := d.Query(`SELECT ` + egressProxyCols + ` FROM egress_proxies ORDER BY sort_order, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EgressProxy
	for rows.Next() {
		var p EgressProxy
		if err := rows.Scan(&p.ID, &p.Name, &p.URL, &p.Note, &p.Enabled, &p.SortOrder, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetEgressProxy 取单条；不存在返回 nil, nil。
func (d *DB) GetEgressProxy(id int64) (*EgressProxy, error) {
	var p EgressProxy
	err := d.QueryRow(`SELECT `+egressProxyCols+` FROM egress_proxies WHERE id=$1`, id).
		Scan(&p.ID, &p.Name, &p.URL, &p.Note, &p.Enabled, &p.SortOrder, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

// CreateEgressProxy 新增一条出口。url 允许为空（= 直连）。
func (d *DB) CreateEgressProxy(name, url, note string, sortOrder int) (*EgressProxy, error) {
	name, url, note, err := normalizeEgressFields(name, url, note)
	if err != nil {
		return nil, err
	}
	if n, err := d.countEgress(); err != nil {
		return nil, err
	} else if n >= MaxEgressProxies {
		return nil, fmt.Errorf("出口数量已达上限 %d", MaxEgressProxies)
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO egress_proxies(name, url, note, sort_order)
VALUES($1,$2,$3,$4) RETURNING id`, name, url, note, sortOrder).Scan(&id); err != nil {
		return nil, err
	}
	return d.GetEgressProxy(id)
}

// UpdateEgressProxy 改一条出口。
func (d *DB) UpdateEgressProxy(id int64, name, url, note string, enabled bool, sortOrder int) (*EgressProxy, error) {
	name, url, note, err := normalizeEgressFields(name, url, note)
	if err != nil {
		return nil, err
	}
	res, err := d.Exec(`UPDATE egress_proxies
SET name=$2, url=$3, note=$4, enabled=$5, sort_order=$6, updated_at=now()
WHERE id=$1`, id, name, url, note, enabled, sortOrder)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("出口不存在: %d", id)
	}
	return d.GetEgressProxy(id)
}

// DeleteEgressProxy 删一条出口。
func (d *DB) DeleteEgressProxy(id int64) error {
	_, err := d.Exec(`DELETE FROM egress_proxies WHERE id=$1`, id)
	return err
}

func (d *DB) countEgress() (int, error) {
	var n int
	err := d.QueryRow(`SELECT count(*) FROM egress_proxies`).Scan(&n)
	return n, err
}

// normalizeEgressFields 校验并归一 name/url/note。
//
// url 为空是合法的（表示"直连"这个特殊条目），非空时只做最基本的 scheme 检查 ——
// 真正的代理连通性由 egress_probe 去测，保存阶段不做网络请求。
func normalizeEgressFields(name, url, note string) (string, string, string, error) {
	name = strings.TrimSpace(name)
	url = strings.TrimSpace(url)
	note = strings.TrimSpace(note)
	if name == "" {
		return "", "", "", fmt.Errorf("出口名称不能为空")
	}
	if len([]rune(name)) > MaxEgressNameRunes {
		return "", "", "", fmt.Errorf("出口名称最多 %d 字", MaxEgressNameRunes)
	}
	if len([]rune(note)) > MaxEgressNoteRunes {
		return "", "", "", fmt.Errorf("备注最多 %d 字", MaxEgressNoteRunes)
	}
	if url != "" && !strings.Contains(url, "://") {
		return "", "", "", fmt.Errorf("代理地址要带 scheme，如 http://127.0.0.1:7892 或 socks5://1.2.3.4:1080")
	}
	return name, url, note, nil
}
