package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/kb"
)

// 同步状态：同一时间只允许一个同步任务跑，界面上能看到进度。
var (
	cveSyncMu      sync.Mutex
	cveSyncRunning bool
	cveSyncLast    *kb.SyncResult
	cveSyncLastAt  time.Time
	// 当前同步的取消函数。界面上的「停止同步」按钮调它 —— 正在拉的 NVD 请求
	// 会被 context 中断，已经写进去的部分保留（同步是逐条 upsert，幂等）。
	cveSyncCancel context.CancelFunc
	// 上一次同步是正常完成还是被人工停掉
	cveSyncStopped bool
)

// 自动更新的开关存在 settings 表里（键 cve_autosync，值 on / off）。
//
// 环境变量 ARTEX_CVE_AUTOSYNC 优先级更高：设成 off 就是强制关（哪怕界面开了），
// 设成 on 就是强制开。这样部署方能在不改库的情况下统一压住。
const (
	cveAutoSyncKey     = "cve_autosync"
	cveAutoSyncEnv     = "ARTEX_CVE_AUTOSYNC"
	cveAutoSyncDefault = "off"
)

// CVE 语料的界面接口。
//
// 为什么单独开一组而不是并进 /api/kb/*：
//
//	knowledge.db  自己打过、验证过的 POC —— 「怎么打」
//	cve.db        公开 CVE 语料 19 万条       —— 「有什么洞」
//
// 两者语义、规模、读写属性都不同（一个是可写的弹药库，一个是只读的公开语料），
// 混在一个页面/一组接口里只会让人分不清「这条能不能直接用」。
// 界面上的「武器库」页加一个 CVE 分区，数据走这两个接口。

// cveStatus 返回语料是否可用、多少条、覆盖哪些年。
func (s *Server) cveStatus(w http.ResponseWriter, r *http.Request) {
	if agent.CVE == nil {
		// 正常路径下这里不该命中：同步用独立连接写，只读连接全程不动。
		// 留这条兜底是为了「同步过程中进程被杀了、连接没重开」这类异常情况 ——
		// 此时文件还在，报"同步中"比报"未附带语料"更接近事实。
		if p := cveFilePath(); p != "" {
			cveSyncMu.Lock()
			running := cveSyncRunning
			cveSyncMu.Unlock()
			writeJSON(w, 200, map[string]any{
				"enabled": true,
				"syncing": running,
				"total":   0,
				"hint":    "语料文件在，但连接暂时关闭（同步进行中）。稍等几秒刷新。",
			})
			return
		}
		writeJSON(w, 200, map[string]any{
			"enabled": false,
			"hint":    "本部署未附带 CVE 语料（redteam/cve.db 不存在）。从发布包拷一份 cve.db 到 redteam/ 下，重启即可。",
		})
		return
	}
	writeJSON(w, 200, map[string]any{
		"enabled": true,
		"total":   agent.CVE.Count(),
		"years":   agent.CVE.Years(),
	})
}

// cveFilePath 只看文件在不在，不依赖 agent.CVE（同步期间它是 nil）。
func cveFilePath() string {
	// 1) 已打开的客户端
	if p := agent.CVEPath(); p != "" {
		return p
	}
	// 2) 从 KB 目录推（这是最可靠的，config.json 里 knowledge_dir 决定的）
	if agent.KB != nil {
		p := filepath.Join(agent.KB.Dir(), "cve.db")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// cveSearchUI 是界面上的检索接口。
//
// 参数和 agent 用的 cve_search 工具一致（q / vendor / product / year / limit），
// 这样「界面上能查到什么」和「agent 能查到什么」永远是同一套结果，不会出现
// 两个入口答案不一样的情况。
func (s *Server) cveSearchUI(w http.ResponseWriter, r *http.Request) {
	if agent.CVE == nil {
		writeErr(w, 503, "CVE 语料未启用（redteam/cve.db 不存在）")
		return
	}
	q := r.URL.Query()

	limit := 50
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 100 {
		limit = 100
	}

	year := 0
	if v := strings.TrimSpace(q.Get("year")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			year = n
		}
	}

	rows, err := agent.CVE.Search(kb.CVEOpts{
		Query:   strings.TrimSpace(q.Get("q")),
		Vendor:  strings.TrimSpace(q.Get("vendor")),
		Product: strings.TrimSpace(q.Get("product")),
		Year:    year,
		Limit:   limit,
	})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"total": agent.CVE.Count(),
		"count": len(rows),
		"items": rows,
	})
}

// cveSync 触发在线增量同步（POST /api/cve/sync?days=7）。
//
// 数据源是 NVD 官方 API，按 lastMod 时间窗拉变更。同步过程中：
//   - 同一时间只跑一个（重复点会返回 409）
//   - 拿到写锁后先关掉只读客户端，写完再重开 —— 否则 query_only 会导致写入失败
func (s *Server) cveSync(w http.ResponseWriter, r *http.Request) {
	if agent.CVE == nil {
		writeErr(w, 503, "CVE 语料未启用（redteam/cve.db 不存在）")
		return
	}

	cveSyncMu.Lock()
	if cveSyncRunning {
		cveSyncMu.Unlock()
		writeErr(w, 409, "已有同步任务在跑，等它结束")
		return
	}
	cveSyncRunning = true
	cveSyncMu.Unlock()

	days := 7
	if v := strings.TrimSpace(r.URL.Query().Get("days")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	if days > 120 {
		days = 120
	}

	dbPath := findCVEPath()
	if dbPath == "" {
		cveSyncMu.Lock()
		cveSyncRunning = false
		cveSyncMu.Unlock()
		writeErr(w, 500, "找不到 cve.db 路径")
		return
	}

	// NVD 有 key 能快很多（5 次/30s → 50 次/30s），从环境变量取
	apiKey := strings.TrimSpace(os.Getenv("NVD_API_KEY"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	cveSyncMu.Lock()
	cveSyncCancel = cancel
	cveSyncStopped = false
	cveSyncMu.Unlock()

	go func() {
		defer func() {
			cveSyncMu.Lock()
			cveSyncRunning = false
			cveSyncCancel = nil
			cveSyncMu.Unlock()
			cancel()
		}()

		// 注意：这里不动 agent.CVE。
		//
		// 早先的写法是「关掉只读连接 → 写 → 重开」，结果同步那几十秒里
		// agent.CVE 是 nil，界面上整个 CVE 页变成"未附带语料"，人以为坏了。
		//
		// 正确做法：同步用自己开的可写连接（SyncCVE 内部开），只读连接全程不动。
		// SQLite 允许多连接并发，写事务提交后只读连接立刻能读到新数据。
		res, err := kb.SyncCVE(ctx, dbPath, days, apiKey)
		cveSyncMu.Lock()
		if err != nil {
			if ctx.Err() == context.Canceled {
				cveSyncStopped = true
				if res == nil {
					res = &kb.SyncResult{Days: days}
				}
				res.Errors = append(res.Errors, "已手动停止")
			} else {
				cveSyncLast = &kb.SyncResult{Days: days, Errors: []string{err.Error()}}
			}
			if res != nil && ctx.Err() == context.Canceled {
				cveSyncLast = res
			}
		} else {
			cveSyncLast = res
		}
		cveSyncLastAt = time.Now()
		cveSyncMu.Unlock()
	}()

	writeJSON(w, 200, map[string]any{
		"started": true,
		"days":    days,
		"hint":    "同步在后台跑，拉 NVD 大概需要 1~2 分钟，完成后刷新页面",
	})
}

// cveSyncStop 停掉正在跑的同步（POST /api/cve/sync/stop）。
//
// 已经写进库的条目保留 —— 同步是逐条 upsert，停下来不会留下半条脏数据。
func (s *Server) cveSyncStop(w http.ResponseWriter, r *http.Request) {
	cveSyncMu.Lock()
	cancel := cveSyncCancel
	running := cveSyncRunning
	cveSyncMu.Unlock()

	if !running || cancel == nil {
		writeJSON(w, 200, map[string]any{"stopped": false, "hint": "当前没有同步在跑"})
		return
	}
	cancel()
	writeJSON(w, 200, map[string]any{"stopped": true, "hint": "已发送停止信号，正在收尾"})
}

// cveSyncStatus 查同步状态（GET /api/cve/sync）。
func (s *Server) cveSyncStatus(w http.ResponseWriter, r *http.Request) {
	cveSyncMu.Lock()
	running := cveSyncRunning
	last := cveSyncLast
	at := cveSyncLastAt
	cveSyncMu.Unlock()

	stopped := cveSyncStopped
	autoOn := s.cveAutoSyncEnabled()

	out := map[string]any{
		"running":  running,
		"stopped":  stopped,
		"autosync": autoOn,
	}
	if !at.IsZero() {
		out["last_at"] = at.Format("2006-01-02 15:04:05")
	}
	if last != nil {
		out["last"] = last
	}
	writeJSON(w, 200, out)
}

// findCVEPath 和 cveFilePath 等价，保留这个名字是为了同步流程里读起来清楚。
func findCVEPath() string { return cveFilePath() }

// startCVEAutoSync 起一个每日自动同步的后台任务。
//
// 开不开由环境变量 ARTEX_CVE_AUTOSYNC 决定：
//
//	未设置 / off  不动（默认，避免离线机器莫名其妙发外网请求）
//	on            每天跑一次，拉最近 2 天
//
// 为什么默认关：这个产品大量部署在隔离的内网和红队跳板上，擅自联网会暴露。
// 想让它保持新鲜的人显式打开就行。
func (s *Server) startCVEAutoSync(ctx context.Context) {
	// 开关在设置页里可改（settings.cve_autosync），环境变量能强制覆盖。
	// 关着的时候也起一个每小时检查一次的循环 —— 否则用户在界面上打开开关后
	// 必须重启才能生效。
	go func() {
		// 启动后先等 10 分钟，别和首启的一堆初始化抢资源
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		var lastRun time.Time
		for {
			if s.cveAutoSyncEnabled() && time.Since(lastRun) >= 24*time.Hour {
				runCVESyncOnce(2)
				lastRun = time.Now()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// runCVESyncOnce 跑一次同步（供定时器和 HTTP 接口共用）。
func runCVESyncOnce(days int) {
	if agent.CVE == nil {
		return
	}
	cveSyncMu.Lock()
	if cveSyncRunning {
		cveSyncMu.Unlock()
		return
	}
	cveSyncRunning = true
	cveSyncMu.Unlock()

	defer func() {
		cveSyncMu.Lock()
		cveSyncRunning = false
		cveSyncMu.Unlock()
	}()

	dbPath := findCVEPath()
	if dbPath == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	res, err := kb.SyncCVE(ctx, dbPath, days, strings.TrimSpace(os.Getenv("NVD_API_KEY")))
	cveSyncMu.Lock()
	if err != nil {
		cveSyncLast = &kb.SyncResult{Days: days, Errors: []string{err.Error()}}
	} else {
		cveSyncLast = res
	}
	cveSyncLastAt = time.Now()
	cveSyncMu.Unlock()
}

// cveAutoSyncEnabled 判断自动更新是否开启。
//
// 优先级：环境变量 > settings 表 > 默认关。
// 环境变量是给部署方用的强制开关（隔离内网环境把它设成 off 就永远不会联网）。
func (s *Server) cveAutoSyncEnabled() bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv(cveAutoSyncEnv))); v != "" {
		switch v {
		case "on", "1", "true", "yes":
			return true
		default:
			return false
		}
	}
	if s == nil || s.m == nil || s.m.pg == nil {
		return false
	}
	var val string
	if err := s.m.pg.QueryRow(`SELECT value FROM settings WHERE key = $1`, cveAutoSyncKey).Scan(&val); err != nil {
		return cveAutoSyncDefault == "on"
	}
	return strings.TrimSpace(val) == "on"
}

// cveAutoSyncGet 读开关（GET /api/cve/autosync）。
func (s *Server) cveAutoSyncGet(w http.ResponseWriter, r *http.Request) {
	forced := strings.TrimSpace(os.Getenv(cveAutoSyncEnv)) != ""
	writeJSON(w, 200, map[string]any{
		"enabled": s.cveAutoSyncEnabled(),
		"forced":  forced,
		"hint": func() string {
			if forced {
				return "被环境变量 " + cveAutoSyncEnv + " 锁定，界面改不动"
			}
			return "开：每天拉一次最近 2 天的变更"
		}(),
	})
}

// cveAutoSyncSet 改开关（POST /api/cve/autosync {"enabled":true}）。
func (s *Server) cveAutoSyncSet(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(os.Getenv(cveAutoSyncEnv)) != "" {
		writeErr(w, 409, "被环境变量 "+cveAutoSyncEnv+" 锁定，不能从界面改")
		return
	}
	if s == nil || s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库不可用")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数解析失败: "+err.Error())
		return
	}
	val := "off"
	if body.Enabled {
		val = "on"
	}
	if _, err := s.m.pg.Exec(`INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, cveAutoSyncKey, val); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"enabled": body.Enabled})
}
