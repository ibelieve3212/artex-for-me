package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CVE 语料的在线增量同步。
//
// 分工：
//
//	随包快照（离线）  redteam/cve.db 里 19 万条，2022-2026，开箱就能查，不联网
//	在线增量（这个文件）  按修改时间从 NVD 官方 API 拉最近的变更，补进同一个库
//
// 两者共存：断网照常用快照；有网时可以点「更新语料」把新的补进来。
//
// 数据源用 NVD（services.nvd.nist.gov）而不是 cvelistV5 的 git 仓库：
//   - NVD 支持 lastModStartDate / lastModEndDate 按修改时间拉，天然是增量
//   - cvelistV5 只能 clone 整个仓库（几个 GB）或者翻 commit，对单机部署太重
//   - 两者都是 NIST/CVE 官方数据，字段能对上

const (
	nvdEndpoint = "https://services.nvd.nist.gov/rest/json/cves/2.0"

	// 无 key 时限流是 5 次请求 / 30 秒，两次之间留 7 秒比较稳
	nvdDelayNoKey = 7 * time.Second
	// 有 key 是 50 次 / 30 秒
	nvdDelayKey = 1 * time.Second

	// NVD 单次最多返回 2000 条
	nvdPageSize = 2000
)

// SyncResult 是一次同步的结果。
type SyncResult struct {
	Days      int      `json:"days"`
	Fetched   int      `json:"fetched"`
	Written   int      `json:"written"`
	Skipped   int      `json:"skipped"`
	From      string   `json:"from"`
	To        string   `json:"to"`
	ElapsedMS int64    `json:"elapsed_ms"`
	Errors    []string `json:"errors,omitempty"`
}

// nvdResp 是 NVD API 的响应结构（只取用得上的字段）。
type nvdResp struct {
	TotalResults    int `json:"totalResults"`
	Vulnerabilities []struct {
		CVE struct {
			ID           string `json:"id"`
			Published    string `json:"published"`
			LastModified string `json:"lastModified"`
			Descriptions []struct {
				Lang  string `json:"lang"`
				Value string `json:"value"`
			} `json:"descriptions"`
			References []struct {
				URL string `json:"url"`
			} `json:"references"`
			Configurations []struct {
				Nodes []struct {
					CPEMatch []struct {
						Criteria string `json:"criteria"`
					} `json:"cpeMatch"`
				} `json:"nodes"`
			} `json:"configurations"`
		} `json:"cve"`
	} `json:"vulnerabilities"`
}

// SyncCVE 从 NVD 拉最近 days 天的变更，写进 cve.db。
//
// 写入策略：INSERT OR REPLACE，然后只对写过的行重建 FTS 条目 —— 不整库 rebuild，
// 19 万条全量重建要十几秒，每次同步都做没必要。
func SyncCVE(ctx context.Context, dbPath string, days int, apiKey string) (*SyncResult, error) {
	if days <= 0 {
		days = 7
	}
	if days > 120 {
		days = 120 // NVD 单次窗口上限，也防止误操作拉太多
	}

	// 同步要写，所以不能用只读连接（OpenCVE 里开了 query_only）
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开语料失败: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// 确认表在
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('cve','cve_fts')`).Scan(&n); err != nil || n < 2 {
		return nil, fmt.Errorf("cve.db 结构不对（缺 cve / cve_fts 表），请用随包版本")
	}

	res := &SyncResult{Days: days}
	started := time.Now()

	to := time.Now().UTC()
	from := to.AddDate(0, 0, -days)
	res.From = from.Format("2006-01-02")
	res.To = to.Format("2006-01-02")

	delay := nvdDelayNoKey
	if apiKey != "" {
		delay = nvdDelayKey
	}

	// 按天分段：NVD 单窗口最多 120 天，但一天一天的拉能拿到更稳的分页边界
	for d := 0; d < days; d++ {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		default:
		}

		dayStart := from.AddDate(0, 0, d)
		dayEnd := dayStart.AddDate(0, 0, 1)

		fetched, written, skipped, errs := syncWindow(ctx, db, dayStart, dayEnd, apiKey)
		res.Fetched += fetched
		res.Written += written
		res.Skipped += skipped
		res.Errors = append(res.Errors, errs...)

		if d < days-1 {
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(delay):
			}
		}
	}

	res.ElapsedMS = time.Since(started).Milliseconds()
	return res, nil
}

// syncWindow 拉一个时间窗（不超过 1 天），处理分页。
func syncWindow(ctx context.Context, db *sql.DB, from, to time.Time, apiKey string) (fetched, written, skipped int, errs []string) {
	startIndex := 0
	for {
		q := url.Values{}
		q.Set("lastModStartDate", from.UTC().Format("2006-01-02T15:04:05.000"))
		q.Set("lastModEndDate", to.UTC().Format("2006-01-02T15:04:05.000"))
		q.Set("resultsPerPage", fmt.Sprint(nvdPageSize))
		q.Set("startIndex", fmt.Sprint(startIndex))

		req, err := http.NewRequestWithContext(ctx, "GET", nvdEndpoint+"?"+q.Encode(), nil)
		if err != nil {
			errs = append(errs, err.Error())
			return
		}
		if apiKey != "" {
			req.Header.Set("apiKey", apiKey)
		}
		req.Header.Set("User-Agent", "ARTEX-cve-sync/1.0")

		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			errs = append(errs, "请求 NVD 失败: "+err.Error())
			return
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()

		if resp.StatusCode != 200 {
			if ctx.Err() != nil {
				return // 被取消，别把"请求中断"当成 NVD 的错误报出来
			}
			errs = append(errs, fmt.Sprintf("NVD 返回 HTTP %d（%s）", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 120)]))))
			return
		}

		var r nvdResp
		if err := json.Unmarshal(body, &r); err != nil {
			// context 取消会让 resp.Body 被截断，JSON 自然解析失败。
			// 这时候不该报"解析失败"—— 那是自己停的，不是数据坏了。
			if ctx.Err() != nil {
				return
			}
			errs = append(errs, "解析 NVD 响应失败: "+err.Error())
			return
		}

		for _, v := range r.Vulnerabilities {
			c := v.CVE
			if !strings.HasPrefix(c.ID, "CVE-") {
				continue
			}
			fetched++

			rec, ok := nvdToRecord(c)
			if !ok {
				skipped++
				continue
			}
			if err := upsertCVE(ctx, db, rec); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", rec.id, err))
				continue
			}
			written++
		}

		startIndex += len(r.Vulnerabilities)
		if startIndex >= r.TotalResults || len(r.Vulnerabilities) == 0 {
			return
		}
	}
}

type cveRecord struct {
	id        string
	year      int
	vendor    string
	products  string
	published string
	desc      string
	refs      string
}

// nvdToRecord 把 NVD 的一条转成我们表里的字段。
//
// 厂商/产品从 CPE 里抠：NVD 的 configurations[].nodes[].cpeMatch[].criteria 形如
//
//	cpe:2.3:a:paloaltonetworks:globalprotect:5.1:*:*:*:*:*:*:*
//	           └── vendor ──┘└── product ──┘
//
// 取前两条拼起来，多了没意义（一个 CVE 常影响十几个产品）。
func nvdToRecord(c struct {
	ID           string `json:"id"`
	Published    string `json:"published"`
	LastModified string `json:"lastModified"`
	Descriptions []struct {
		Lang  string `json:"lang"`
		Value string `json:"value"`
	} `json:"descriptions"`
	References []struct {
		URL string `json:"url"`
	} `json:"references"`
	Configurations []struct {
		Nodes []struct {
			CPEMatch []struct {
				Criteria string `json:"criteria"`
			} `json:"cpeMatch"`
		} `json:"nodes"`
	} `json:"configurations"`
}) (cveRecord, bool) {
	// 描述优先 en
	desc := ""
	for _, d := range c.Descriptions {
		if d.Lang == "en" {
			desc = d.Value
			break
		}
	}
	if desc == "" && len(c.Descriptions) > 0 {
		desc = c.Descriptions[0].Value
	}
	if strings.TrimSpace(desc) == "" {
		return cveRecord{}, false
	}

	// 日期：NVD 给的是 "02/01/2023 01:15:08"（美式），转成 2023-02-01
	published := ""
	if t, err := time.Parse("01/02/2006 15:04:05", c.Published); err == nil {
		published = t.Format("2006-01-02")
	}

	year := 0
	if parts := strings.Split(c.ID, "-"); len(parts) >= 2 {
		if y, err := time.Parse("2006", parts[1]); err == nil {
			year = y.Year()
		}
	}

	// 从 CPE 抠厂商/产品
	var vendors, products []string
	seenV := map[string]bool{}
	seenP := map[string]bool{}
	for _, cfg := range c.Configurations {
		for _, node := range cfg.Nodes {
			for _, m := range node.CPEMatch {
				// cpe:2.3:a:vendor:product:...
				parts := strings.Split(m.Criteria, ":")
				if len(parts) < 5 {
					continue
				}
				v := strings.TrimSpace(parts[3])
				p := strings.TrimSpace(parts[4])
				if v != "" && v != "*" && !seenV[v] && len(vendors) < 3 {
					seenV[v] = true
					vendors = append(vendors, v)
				}
				if p != "" && p != "*" && !seenP[p] && len(products) < 4 {
					seenP[p] = true
					products = append(products, p)
				}
			}
		}
	}

	var refs []string
	for _, r := range c.References {
		if len(refs) >= 5 {
			break
		}
		refs = append(refs, r.URL)
	}
	refsJSON := "[]"
	if len(refs) > 0 {
		b, _ := json.Marshal(refs)
		refsJSON = string(b)
	}

	return cveRecord{
		id:        c.ID,
		year:      year,
		vendor:    strings.Join(vendors, ", "),
		products:  strings.Join(products, ", "),
		published: published,
		desc:      desc,
		refs:      refsJSON,
	}, true
}

// upsertCVE 写一条，并同步它的 FTS 条目。
//
// FTS5 的外部内容表（content='cve'）不会自动跟着主表变，必须手工维护：
// 先按 rowid 删旧索引，再插新的。
func upsertCVE(ctx context.Context, db *sql.DB, r cveRecord) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 查旧的 rowid + 旧值（用于删 FTS）
	var oldRowid sql.NullInt64
	var oldID, oldVendor, oldProducts, oldDesc sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT rowid, id, vendor, products, desc FROM cve WHERE id = ?`, r.id).
		Scan(&oldRowid, &oldID, &oldVendor, &oldProducts, &oldDesc)
	if err != nil && err != sql.ErrNoRows {
		return err
	}

	if oldRowid.Valid {
		// 删旧 FTS 条目（外部内容表的 delete 要走特殊语法）
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO cve_fts(cve_fts, rowid, id, vendor, products, desc) VALUES('delete', ?, ?, ?, ?, ?)`,
			oldRowid.Int64, oldID.String, oldVendor.String, oldProducts.String, oldDesc.String); err != nil {
			// 索引里本来没有也能继续，不当作致命错误
			log.Printf("[cve] 删旧索引失败（忽略）: %v", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO cve (id, year, vendor, products, published, desc, refs) VALUES (?,?,?,?,?,?,?)`,
		r.id, r.year, r.vendor, r.products, r.published, r.desc, r.refs); err != nil {
		return err
	}

	var rowid int64
	if err := tx.QueryRowContext(ctx, `SELECT rowid FROM cve WHERE id = ?`, r.id).Scan(&rowid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO cve_fts(rowid, id, vendor, products, desc) VALUES (?, ?, ?, ?, ?)`,
		rowid, r.id, r.vendor, r.products, r.desc); err != nil {
		return err
	}

	return tx.Commit()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
