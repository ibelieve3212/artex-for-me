package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── 空间清理页（/storage）──────────────────────────────────────────────────────
//
// 这一页解决的是「盘被工作区吃满，但不知道吃掉它的是谁」。
//
// 判定逻辑一行都没有重写：扫描用的是 workspace_retention.go 里那套
// scanWorkspaceDir —— 和自动清理同一个 walker、同一份白名单、同一个静默期。
// 页面上看到的「可回收 3.2 GB」和点下去真删掉的东西必然对得上，这一点比
// 多省几百 MB 重要得多。
//
// 与自动清理的唯一差别是触发者和粒度：
//   - 自动清理自己按意图（intent）走 DB，只碰终态意图；
//   - 这一页按任务（task）走，人工指定，所以必须挡住正在跑的任务。

const (
	// storageScanInterval 是扫描结果的新鲜期。全量 walk 24 GB 要几十秒，
	// 不能每次打开页面都跑一遍。
	storageScanInterval = 5 * time.Minute

	// storageReclaimPathLimit 是报告里每任务最多列多少条路径。
	// 只用于「我到底删了什么」的抽查，不追求完整。
	storageReclaimPathLimit = 50
)

// storageTaskRow 是页面表格的一行。
type storageTaskRow struct {
	TaskID       string           `json:"task_id"`
	Name         string           `json:"name"`
	Status       string           `json:"status"`
	Running      bool             `json:"running"`
	TotalBytes   int64            `json:"total_bytes"`
	Reclaimable  map[string]int64 `json:"reclaimable"`
	ReclaimBytes int64            `json:"reclaim_bytes"`
	LastWrite    time.Time        `json:"last_write"`
}

// storageOverview 是 GET /api/storage/overview 的响应。
type storageOverview struct {
	ScannedAt       time.Time         `json:"scanned_at"`
	Scanning        bool              `json:"scanning"`
	FreeBytes       int64             `json:"free_bytes"`
	DiskBytes       int64             `json:"disk_bytes"`
	TasksBytes      int64             `json:"tasks_bytes"`
	WindowHours     int               `json:"window_hours"`
	RepoWindowHours int               `json:"repo_window_hours"`
	Categories      []string          `json:"categories"`
	Labels          map[string]string `json:"labels"`
	Tasks           []storageTaskRow  `json:"tasks"`
	Error           string            `json:"error,omitempty"`
}

// storageScanState 是进程内的扫描缓存。同一时刻只允许一个扫描在跑 ——
// 两个并发 walk 24 GB 会把 IO 打满，反而拖慢正在跑的任务。
type storageScanState struct {
	mu       sync.Mutex
	overview storageOverview
	at       time.Time
	scanning bool
}

var errStorageNoDB = errors.New("数据库未就绪，无法枚举任务")

// storageGetOverview 返回缓存的扫描结果；需要时在后台触发一次重扫。
func (s *Server) storageGetOverview(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1"

	s.storage.mu.Lock()
	ov := s.storage.overview
	stale := s.storage.at.IsZero() || time.Since(s.storage.at) > storageScanInterval
	ov.Scanning = s.storage.scanning
	s.storage.mu.Unlock()

	if refresh || stale {
		s.storageTriggerScan()
		s.storage.mu.Lock()
		ov = s.storage.overview
		ov.Scanning = s.storage.scanning
		s.storage.mu.Unlock()
	}
	if ov.Categories == nil {
		ov.Categories = reclaimCategoryOrder
		ov.Labels = reclaimCategoryLabels
	}
	writeJSON(w, 200, ov)
}

// storageTriggerScan 在后台跑一次全量扫描。已有扫描在跑时直接返回。
func (s *Server) storageTriggerScan() {
	s.storage.mu.Lock()
	if s.storage.scanning {
		s.storage.mu.Unlock()
		return
	}
	s.storage.scanning = true
	ov := s.storage.overview
	ov.Scanning = true
	s.storage.overview = ov
	s.storage.mu.Unlock()

	go func() {
		next, err := s.scanStorage()
		s.storage.mu.Lock()
		defer s.storage.mu.Unlock()
		s.storage.scanning = false
		next.Scanning = false
		if err != nil {
			// 失败不清空上一次结果：一份旧数字比「一片空白」有用。
			next.Error = err.Error()
			if s.storage.overview.ScannedAt.IsZero() {
				s.storage.overview = next
			} else {
				s.storage.overview.Error = err.Error()
			}
			return
		}
		s.storage.overview = next
		s.storage.at = time.Now()
	}()
}

// scanStorage 是全量扫描本体：枚举任务 → 逐个目录出可回收清单。
func (s *Server) scanStorage() (storageOverview, error) {
	ov := storageOverview{
		ScannedAt:  time.Now(),
		Categories: reclaimCategoryOrder,
		Labels:     reclaimCategoryLabels,
		Tasks:      []storageTaskRow{},
	}
	if s.m == nil || s.m.dir == "" {
		return ov, errors.New("数据目录未配置")
	}
	if free, total, err := diskUsage(s.m.dir); err == nil {
		ov.FreeBytes, ov.DiskBytes = free, total
	}

	// 自动清理关掉时（hours = 0）这一页仍然要能看能清 —— 人工触发是显式动作，
	// 用默认窗口即可，不该因为自动清理关闭就整页失效。
	hours := s.m.workspaceCacheHours()
	if hours <= 0 {
		hours = defaultWorkspaceCacheHours
	}
	repoHours := hours
	if repoHours < workspaceRepoMinHours {
		repoHours = workspaceRepoMinHours
	}
	ov.WindowHours, ov.RepoWindowHours = hours, repoHours
	now := time.Now()
	cacheCutoff := now.Add(-time.Duration(hours) * time.Hour)
	repoCutoff := now.Add(-time.Duration(repoHours) * time.Hour)

	if s.m.pg == nil {
		return ov, errStorageNoDB
	}
	rows, err := s.m.pg.Query(`
		SELECT id, COALESCE(NULLIF(name,''), NULLIF(goal,''), ''), status
		FROM tasks WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return ov, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id     int64
			name   string
			status string
		)
		if err := rows.Scan(&id, &name, &status); err != nil {
			continue
		}
		taskID := strconv.FormatInt(id, 10)
		row := storageTaskRow{
			TaskID: taskID,
			Name:   name,
			Status: status,
			Reclaimable: map[string]int64{
				reclaimSource: 0, reclaimArchive: 0, reclaimCache: 0,
				reclaimScratch: 0, reclaimCoreDump: 0,
			},
		}
		if _, running := s.m.Task(taskID); running {
			row.Running = true
		}
		dir := filepath.Join(s.m.dir, "tasks", taskID)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			sc := scanWorkspaceDir(dir, cacheCutoff, repoCutoff)
			row.TotalBytes = sc.Total
			row.LastWrite = sc.LastWrite
			for cat, bytes := range sc.BytesByCategory() {
				row.Reclaimable[cat] = bytes
				row.ReclaimBytes += bytes
			}
		}
		ov.TasksBytes += row.TotalBytes
		ov.Tasks = append(ov.Tasks, row)
	}
	if err := rows.Err(); err != nil {
		return ov, err
	}
	sort.Slice(ov.Tasks, func(i, j int) bool {
		if ov.Tasks[i].TotalBytes != ov.Tasks[j].TotalBytes {
			return ov.Tasks[i].TotalBytes > ov.Tasks[j].TotalBytes
		}
		return ov.Tasks[i].TaskID < ov.Tasks[j].TaskID
	})
	return ov, nil
}

// storageReclaimRequest 是 POST /api/storage/reclaim 的请求体。
type storageReclaimRequest struct {
	TaskIDs    []string `json:"task_ids"`
	Categories []string `json:"categories"`
	DryRun     bool     `json:"dry_run"`
}

type storageReclaimTaskReport struct {
	TaskID     string           `json:"task_id"`
	Freed      int64            `json:"freed"`
	Items      int              `json:"items"`
	ByCategory map[string]int64 `json:"by_category"`
	Paths      []string         `json:"paths,omitempty"`
	Skipped    string           `json:"skipped,omitempty"`
	Error      string           `json:"error,omitempty"`
}

type storageReclaimReport struct {
	DryRun bool                       `json:"dry_run"`
	Freed  int64                      `json:"freed"`
	Items  int                        `json:"items"`
	Tasks  []storageReclaimTaskReport `json:"tasks"`
}

// storageReclaim 按任务删掉可回收内容，返回逐任务的释放报告。
//
// 正在跑的任务一律拒绝 —— 前端会置灰，但这里必须再挡一次：页面上的勾选状态
// 是客户端说了算的，删掉正在跑的祖先目录会直接把一次任务做废。
func (s *Server) storageReclaim(w http.ResponseWriter, r *http.Request) {
	var body storageReclaimRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	if len(body.TaskIDs) == 0 {
		writeErr(w, 400, "task_ids 不能为空")
		return
	}
	if len(body.TaskIDs) > 64 {
		writeErr(w, 400, "一次最多清理 64 个任务")
		return
	}
	want := map[string]bool{}
	for _, c := range body.Categories {
		if _, ok := reclaimCategoryLabels[c]; !ok {
			writeErr(w, 400, "未知的清理类别: "+c)
			return
		}
		want[c] = true
	}

	hours := s.m.workspaceCacheHours()
	if hours <= 0 {
		hours = defaultWorkspaceCacheHours
	}
	repoHours := hours
	if repoHours < workspaceRepoMinHours {
		repoHours = workspaceRepoMinHours
	}
	now := time.Now()
	cacheCutoff := now.Add(-time.Duration(hours) * time.Hour)
	repoCutoff := now.Add(-time.Duration(repoHours) * time.Hour)

	report := storageReclaimReport{DryRun: body.DryRun, Tasks: []storageReclaimTaskReport{}}
	for _, taskID := range body.TaskIDs {
		taskID = strings.TrimSpace(taskID)
		entry := storageReclaimTaskReport{
			TaskID:     taskID,
			ByCategory: map[string]int64{},
		}
		// 路径是拼出来的，不是客户端随便给的：不是纯数字一律不认。
		if !isAllDigits(taskID) {
			entry.Skipped = "任务 ID 非法"
			report.Tasks = append(report.Tasks, entry)
			continue
		}
		if _, running := s.m.Task(taskID); running {
			entry.Skipped = "任务正在运行"
			report.Tasks = append(report.Tasks, entry)
			continue
		}
		dir := filepath.Join(s.m.dir, "tasks", taskID)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			entry.Skipped = "工作区不存在"
			report.Tasks = append(report.Tasks, entry)
			continue
		}

		sc := scanWorkspaceDir(dir, cacheCutoff, repoCutoff)
		var items []workspaceReclaimItem
		for _, it := range sc.Items {
			if len(want) > 0 && !want[it.Category] {
				continue
			}
			items = append(items, it)
		}
		if len(items) == 0 {
			entry.Skipped = "没有到期的可回收内容"
			report.Tasks = append(report.Tasks, entry)
			continue
		}

		var freed int64
		if body.DryRun {
			for _, it := range items {
				entry.ByCategory[it.Category] += it.Bytes
				freed += it.Bytes
			}
		} else {
			freed, _ = applyWorkspaceReclaim(items)
			// 报告按实际删除结果重新算：apply 会因为个别条目失败而少释放。
			entry.ByCategory = map[string]int64{}
			for _, it := range items {
				entry.ByCategory[it.Category] += it.Bytes
			}
		}
		entry.Freed = freed
		entry.Items = len(items)
		for _, it := range items {
			if len(entry.Paths) >= storageReclaimPathLimit {
				break
			}
			entry.Paths = append(entry.Paths, it.Path)
		}
		report.Freed += freed
		report.Items += len(items)
		report.Tasks = append(report.Tasks, entry)

		if !body.DryRun {
			log.Printf("[storage] 人工清理任务 #%s：%d 项，释放 %.1f MB（窗口 %dh / %dh）",
				taskID, len(items), float64(freed)/1048576, hours, repoHours)
		}
	}

	if !body.DryRun {
		// 缓存里的数字已经过期，下一次打开页面重新扫。
		s.storage.mu.Lock()
		s.storage.at = time.Time{}
		s.storage.mu.Unlock()
	}
	writeJSON(w, 200, report)
}
