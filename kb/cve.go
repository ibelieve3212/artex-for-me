package kb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// CVE 语料查询层。
//
// 数据来源：CVEProject/cvelistV5（官方，CC0）→ 预转成 SQLite FTS5。
// 当前规模：19.1 万条，2022-2026。
//
// 和 knowledge.db 的分工：
//
//	knowledge.db   自己打过、验证过的 POC（450 条，kb_curator 维护）
//	cve.db         公开 CVE 语料（19 万条，只读）
//
// 两者语义不同，所以分开放、分成两个工具：
// 打点前先 cve_search 查"这个组件有什么已知漏洞"，命中再 kb_search 看"有没有能直接用的 POC"。

// CVEClient 是 cve.db 的只读客户端。
type CVEClient struct {
	db   *sql.DB
	path string
}

// CVEOpts 是一次检索的条件。零值字段表示不过滤。
type CVEOpts struct {
	Query   string // 关键词（产品名 / 组件 / 描述词），走 FTS5
	Vendor  string // 厂商，子串匹配
	Product string // 产品，子串匹配
	Year    int    // 只查某一年
	Limit   int    // 最多返回多少条，默认 20，上限 100
}

// CVEEntry 是一条 CVE。
type CVEEntry struct {
	ID        string   `json:"id"`
	Year      int      `json:"year"`
	Vendor    string   `json:"vendor,omitempty"`
	Products  string   `json:"products,omitempty"`
	Published string   `json:"published,omitempty"`
	Desc      string   `json:"desc"`
	Refs      []string `json:"refs,omitempty"`
}

// OpenCVE 打开 cve.db。文件不存在时返回 (nil, nil) —— 表示"这个部署没带语料"，
// 调用方按未启用来处理，不要当成错误。
func OpenCVE(path string) (*CVEClient, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	// query_only：这是只读语料，杜绝任何写入把包里的文件改脏
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=query_only(true)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32768)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 CVE 语料失败: %w", err)
	}
	// 只读查询，高并发 300 workers 下可多连接并发查，避免 4 连接排队
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(8)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 CVE 语料失败: %w", err)
	}
	c := &CVEClient{db: db, path: path}
	// 快速自检：表在不在、FTS5 能不能用。失败就当作没语料，别让整个启动挂在这。
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type IN ('table','view') AND name IN ('cve','cve_fts')`).Scan(&n); err != nil || n < 2 {
		_ = db.Close()
		return nil, nil
	}
	return c, nil
}

// Path 返回语料文件路径。
func (c *CVEClient) Path() string {
	if c == nil {
		return ""
	}
	return c.path
}

// Close 关掉连接。
func (c *CVEClient) Close() error {
	if c == nil || c.db == nil {
		return nil
	}
	return c.db.Close()
}

// Count 返回语料总条数（给 UI 显示"19 万条"用）。
func (c *CVEClient) Count() int {
	if c == nil || c.db == nil {
		return 0
	}
	var n int
	if err := c.db.QueryRow(`SELECT count(*) FROM cve`).Scan(&n); err != nil {
		return 0
	}
	return n
}

// ftsQuote 把用户输入转成安全的 FTS5 查询串。
//
// FTS5 的查询语法里 - + * : NEAR OR AND NOT ( ) 都是运算符，产品名里带连字符
// 极常见（PAN-OS、Log4j-1.2、thinkphp-5.1），不转义会直接报
// `no such column: OS` 这种莫名错误。这里把每个词单独用双引号包起来，
// 变成短语匹配，运算符全部失效。
func ftsQuote(q string) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	out := make([]string, 0, len(fields))
	for _, w := range fields {
		// 双引号在 FTS5 里用两个双引号转义
		out = append(out, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	return strings.Join(out, " ")
}

// Search 查语料。
//
// 有三条路径：
//   - 有 Query：走 FTS5，按 rank 排序（最相关在前）
//   - 只有 Vendor/Product/Year：走普通 WHERE（LIKE / 等值），按年份倒序
//   - 都没有：返回最近的 N 条（相当于浏览）
func (c *CVEClient) Search(o CVEOpts) ([]CVEEntry, error) {
	if c == nil || c.db == nil {
		return nil, nil
	}
	limit := o.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	var (
		sb   strings.Builder
		args []any
	)

	if q := ftsQuote(o.Query); q != "" {
		// FTS5 路径：先按 rank 取候选，再在外面按 vendor/product/year 过滤
		sb.WriteString(`SELECT c.id, c.year, c.vendor, c.products, c.published, c.desc, c.refs
FROM cve_fts f JOIN cve c ON c.rowid = f.rowid
WHERE cve_fts MATCH ?`)
		args = append(args, q)
		if o.Year > 0 {
			sb.WriteString(` AND c.year = ?`)
			args = append(args, o.Year)
		}
		if v := strings.TrimSpace(o.Vendor); v != "" {
			sb.WriteString(` AND c.vendor LIKE ?`)
			args = append(args, "%"+v+"%")
		}
		if p := strings.TrimSpace(o.Product); p != "" {
			sb.WriteString(` AND c.products LIKE ?`)
			args = append(args, "%"+p+"%")
		}
		sb.WriteString(` ORDER BY rank LIMIT ?`)
		args = append(args, limit)
	} else {
		// 无关键词：按条件过滤，或直接浏览最近的
		sb.WriteString(`SELECT id, year, vendor, products, published, desc, refs FROM cve WHERE 1=1`)
		if o.Year > 0 {
			sb.WriteString(` AND year = ?`)
			args = append(args, o.Year)
		}
		if v := strings.TrimSpace(o.Vendor); v != "" {
			sb.WriteString(` AND vendor LIKE ?`)
			args = append(args, "%"+v+"%")
		}
		if p := strings.TrimSpace(o.Product); p != "" {
			sb.WriteString(` AND products LIKE ?`)
			args = append(args, "%"+p+"%")
		}
		sb.WriteString(` ORDER BY published DESC, id DESC LIMIT ?`)
		args = append(args, limit)
	}

	rows, err := c.db.Query(sb.String(), args...)
	if err != nil {
		// FTS5 语法错误（极少见，ftsQuote 已经处理了运算符）不应该让整个工具挂掉
		return nil, fmt.Errorf("查询 CVE 语料失败: %w", err)
	}
	defer rows.Close()

	var out []CVEEntry
	for rows.Next() {
		var (
			e       CVEEntry
			refsRaw string
		)
		if err := rows.Scan(&e.ID, &e.Year, &e.Vendor, &e.Products, &e.Published, &e.Desc, &refsRaw); err != nil {
			continue
		}
		if refsRaw != "" && refsRaw != "[]" {
			var refs []string
			if json.Unmarshal([]byte(refsRaw), &refs) == nil {
				// 引用太多没意义，只留前 5 条
				if len(refs) > 5 {
					refs = refs[:5]
				}
				e.Refs = refs
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Years 返回语料覆盖的年份分布（给 UI 或 prompt 里说明"覆盖到哪年"用）。
func (c *CVEClient) Years() []string {
	if c == nil || c.db == nil {
		return nil
	}
	rows, err := c.db.Query(`SELECT year, count(*) FROM cve GROUP BY year ORDER BY year`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var y, n int
		if rows.Scan(&y, &n) == nil {
			out = append(out, fmt.Sprintf("%d:%d", y, n))
		}
	}
	sort.Strings(out)
	return out
}
