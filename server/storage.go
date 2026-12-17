package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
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
// 页面上看到的「可回收 3.2 GB」和点下去真删掉的东西必然对得上。
//
// 两个关键口径，和自动清理严格对齐：
//
//  1. 只清**已结束意图**（done/blocked/exhausted/stopped）的目录。
//     任务根目录（planner 的工作区）和 open/running 意图一律不碰 —— 那是
//     正在被写的地方。所以「任务在跑」不等于「它的工作区不能动」：一个跑了
//     三天、结束了几十个意图的任务，照样有大量可回收内容。
//  2. running 的判定看数据库里的意图状态，不看内存里有没有 Task。
//     Manager.tasks 在启动时把**所有**任务都装了进去（LoadExisting），
//     拿它当「在跑」会让每个任务都显示运行中 —— 这是这里踩过的坑。

const (
	// storageScanInterval 是扫描结果的新鲜期。全量 walk 26 GB 要几分钟，
	// 页面开着的时候不能每 5 分钟就把整棵树重走一遍 —— 那会和正在跑的任务
	// 抢 IO。15 分钟够用，急的时候页面上有「重新扫描」。
	storageScanInterval = 15 * time.Minute

	// storageReclaimPathLimit 是报告里每任务最多列多少条路径。
	// 只用于「我到底删了什么」的抽查，不追求完整。
	storageReclaimPathLimit = 50
)

// storageTaskRow 是页面表格的一行。
type storageTaskRow struct {
	TaskID        string           `json:"task_id"`
	Name          string           `json:"name"`
	Status        string           `json:"status"`
	Running       bool             `json:"running"`        // 有 open/running 意图
	ActiveIntents int              `json:"active_intents"` // 正在跑的意图数
	DoneIntents   int              `json:"done_intents"`   // 已结束、可回收的意图数
	TotalBytes    int64            `json:"total_bytes"`
	Reclaimable   map[string]int64 `json:"reclaimable"`
	ReclaimBytes  int64            `json:"reclaim_bytes"`
	LastWrite     time.Time        `json:"last_write"`
}

// storageOverview 是 GET /api/storage/overview 的响应。
type storageOverview struct {
	ScannedAt       time.Time `json:"scanned_at"`
	Scanning        bool      `json:"scanning"`
	FreeBytes       int64     `json:"free_bytes"`
	DiskBytes       int64     `json:"disk_bytes"`
	TasksBytes      int64     `json:"tasks_bytes"`
	WindowHours     float64   `json:"window_hours"`
	RepoWindowHours float64   `json:"repo_window_hours"`
	// CacheHours / MinFreeMB 是自动清理的两个可调参数（原值，0 有特殊含义：
	// CacheHours=0 关闭自动清理，MinFreeMB=0 关闭紧急模式；CacheHours 支持如 0.5 这样的小数）。
	CacheHours float64 `json:"cache_hours"`
	MinFreeMB  int     `json:"min_free_mb"`
	// 意图收敛的三个参数：模式（record / delete）、结束后延迟多少秒开始收敛、
	// 记录保留多少天。
	CleanupMode                   string            `json:"cleanup_mode"`
	CleanupDelaySeconds           int               `json:"cleanup_delay_seconds"`
	RecordRetentionDays           int               `json:"record_retention_days"`
	WorkerTranscriptRetentionDays int               `json:"worker_transcript_retention_days"`
	Categories                    []string          `json:"categories"`
	Labels              map[string]string `json:"labels"`
	Tasks               []storageTaskRow  `json:"tasks"`
	Error               string            `json:"error,omitempty"`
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
		// 扫描里任何一处 panic 都不能让 scanning 永远停在 true：这个标志一旦
		// 卡住，页面就永远是「扫描中」，而且没有别的重试入口。
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[storage] 扫描 panic: %v", r)
				s.storage.mu.Lock()
				s.storage.scanning = false
				ov := s.storage.overview
				ov.Scanning = false
				ov.Error = fmt.Sprintf("扫描中断: %v", r)
				s.storage.overview = ov
				s.storage.mu.Unlock()
			}
		}()

		next, err := s.scanStorage()

		s.storage.mu.Lock()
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
			s.storage.mu.Unlock()
			return
		}
		s.storage.overview = next
		s.storage.at = time.Now()
		s.storage.mu.Unlock()
	}()
}

// storageWindow 返回本轮用的两个静默期。ignoreIdle 时都归零 ——
// 只对已结束意图及非规范子目录生效，所以「忽略静默期」不会碰到正在跑的意图。
// 取消 24h 硬锁后，work/ 与 repos/ 直接跟随用户配置的保留窗口（并在磁盘紧张时进入紧急窗口）。
func (s *Server) storageWindow(ignoreIdle bool) (hours, repoHours float64, cacheCutoff, repoCutoff time.Time) {
	hours = s.m.workspaceCacheHours()
	if hours <= 0 {
		// 自动清理关掉时这一页仍然要能看能清 —— 人工触发是显式动作，
		// 用默认窗口即可，不该因为自动清理关闭就整页失效。
		hours = defaultWorkspaceCacheHours
	}
	eff := hoursToDuration(hours)
	if !ignoreIdle && s.m != nil && s.m.dir != "" {
		if free, err := diskFreeBytes(s.m.dir); err == nil {
			if w := retentionWindow(hours, free, s.m.workspaceMinFreeMB()); w > 0 && w < eff {
				eff = w
			}
		}
	}
	effHours := math.Round((float64(eff)/float64(time.Hour))*100) / 100
	if ignoreIdle {
		now := time.Now()
		return effHours, effHours, now, now
	}
	now := time.Now()
	cutoff := now.Add(-eff)
	return effHours, effHours, cutoff, cutoff
}

// storageIntentSets 读出每个任务的「已结束意图」与「在跑意图」目录集合。
//
// 已结束意图以及 agent 自建的非规范子目录（例如 tasks/79/irelease、tasks/79/igitfull）
// 里的派生目录都可以按静默期回收；只有正在跑（open/running）的数字意图目录 `i<id>`
// 以及 artifacts / releases 证据目录受绝对保护。
func (s *Server) storageIntentSets() (terminal map[int64]map[string]bool, active map[int64]map[string]bool, err error) {
	terminal = map[int64]map[string]bool{}
	active = map[int64]map[string]bool{}

	rows, err := s.m.pg.Query(`
		SELECT t.id, n.id
		FROM exploration_nodes n
		JOIN tasks t ON t.exploration_id = n.exploration_id
		WHERE t.deleted_at IS NULL AND n.kind='intent'
		  AND n.state IN ('done','blocked','exhausted','stopped')`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var taskID, intentID int64
		if err := rows.Scan(&taskID, &intentID); err != nil {
			continue
		}
		set := terminal[taskID]
		if set == nil {
			set = map[string]bool{}
			terminal[taskID] = set
		}
		set["i"+strconv.FormatInt(intentID, 10)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		// 查不全就一个都不允许清：把「读失败」当成「都能回收」会删错东西。
		return nil, nil, err
	}

	actRows, err := s.m.pg.Query(`
		SELECT t.id, n.id
		FROM exploration_nodes n
		JOIN tasks t ON t.exploration_id = n.exploration_id
		WHERE t.deleted_at IS NULL AND n.kind='intent' AND n.state IN ('open','running')`)
	if err != nil {
		return nil, nil, err
	}
	for actRows.Next() {
		var taskID, intentID int64
		if err := actRows.Scan(&taskID, &intentID); err != nil {
			continue
		}
		set := active[taskID]
		if set == nil {
			set = map[string]bool{}
			active[taskID] = set
		}
		set["i"+strconv.FormatInt(intentID, 10)] = true
	}
	actRows.Close()
	if err := actRows.Err(); err != nil {
		return nil, nil, err
	}
	return terminal, active, nil
}

// isCanonicalIntentDir 判断目录名是否为标准数字意图目录（i<纯数字>）。
func isCanonicalIntentDir(name string) bool {
	return len(name) > 1 && name[0] == 'i' && isAllDigits(name[1:])
}

// filterReclaimableItems 过滤出任务目录下允许回收的项目：
//   - 标准数字意图目录 `i<id>`：必须在 terminal 集合里（排除 open/running 与未知数字意图）；
//   - agent 自行创建的非规范工作子目录（如 irelease/、igitfull/、i-custom-diff/）：
//     不在 active 集合且不在证据保留目录（artifacts/releases/output）内，允许按静默期回收其中的派生子目录/压缩包。
func filterReclaimableItems(root string, items []workspaceReclaimItem, terminal, active map[string]bool) []workspaceReclaimItem {
	out := make([]workspaceReclaimItem, 0, len(items))
	for _, it := range items {
		rel, err := filepath.Rel(root, it.Path)
		if err != nil {
			continue
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) < 2 {
			// 任务根目录直接下的顶层文件/目录（planner 根工作区）不动。
			continue
		}
		first := parts[0]
		if workspaceKeepDirs[first] || first == "output" {
			continue
		}
		if active[first] {
			continue
		}
		if isCanonicalIntentDir(first) {
			if terminal[first] {
				out = append(out, it)
			}
			continue
		}
		// 非规范自建子目录（如 irelease/downloads、igitfull/repos）：只要不是活跃意图且已过静默期即可回收。
		out = append(out, it)
	}
	return out
}

// filterTerminalItems 保留旧签名供兼容，等价于仅匹配 terminal 集合。
func filterTerminalItems(root string, items []workspaceReclaimItem, terminal map[string]bool) []workspaceReclaimItem {
	return filterReclaimableItems(root, items, terminal, nil)
}

// storageWalkWorkers 是遍历任务目录的并发度。单个 walk 的瓶颈是 stat 调用，
// 4 路足够吃满 4 核，再多只会和正在跑的任务抢 IO。
const storageWalkWorkers = 4

// sortStorageTasks 按占用降序，占用相同按 ID 升序，保证页面顺序稳定。
func sortStorageTasks(ov storageOverview) storageOverview {
	sort.Slice(ov.Tasks, func(i, j int) bool {
		if ov.Tasks[i].TotalBytes != ov.Tasks[j].TotalBytes {
			return ov.Tasks[i].TotalBytes > ov.Tasks[j].TotalBytes
		}
		return ov.Tasks[i].TaskID < ov.Tasks[j].TaskID
	})
	return ov
}

// publishStorageScan 把当前进度写进缓存，页面下一次 poll 就能读到。
//
// Tasks 必须拷贝：调用方随后还会 append，同一个底层数组会被并发读。
// ScannedAt 为零时沿用上一次的真实扫描时间 —— 进度中的快照不该把
// 「上次扫描」清成零值。
func (s *Server) publishStorageScan(ov storageOverview) {
	ov.Scanning = true
	ov.Tasks = append([]storageTaskRow(nil), ov.Tasks...)
	s.storage.mu.Lock()
	if ov.ScannedAt.IsZero() {
		ov.ScannedAt = s.storage.overview.ScannedAt
	}
	s.storage.overview = ov
	s.storage.mu.Unlock()
}

// scanStorage 是全量扫描本体，分两段发布结果：
//
//  1. 磁盘占用、设置、意图集合都是常数级开销，先发布一次。页面一打开就有
//     真实的磁盘百分比和参数，不用等 walk 走完。
//  2. 任务目录逐个走完就发布一次，数字一直往里填。
//
// 之前是「全部走完才赋值」：26 GB 在 4 核机器上要十几分钟，那段时间页面
// 整个是 0 B / 0 个任务 / 0 小时，看起来就像卡死。
func (s *Server) scanStorage() (storageOverview, error) {
	started := time.Now()

	ov := storageOverview{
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
	if s.m.pg == nil {
		return ov, errStorageNoDB
	}
	ov.CacheHours = s.m.workspaceCacheHours()
	ov.MinFreeMB = s.m.workspaceMinFreeMB()
	ov.CleanupMode = s.m.cleanupMode()
	ov.CleanupDelaySeconds = int(s.m.cleanupDelay() / time.Second)
	ov.RecordRetentionDays = s.m.recordRetentionDays()
	ov.WorkerTranscriptRetentionDays = s.m.workerTranscriptRetentionDays()

	hours, repoHours, cacheCutoff, repoCutoff := s.storageWindow(false)
	ov.WindowHours, ov.RepoWindowHours = hours, repoHours

	terminal, active, err := s.storageIntentSets()
	if err != nil {
		return ov, err
	}

	// 第一段：磁盘与参数先落地。
	s.publishStorageScan(ov)

	type taskSeed struct {
		id     int64
		name   string
		status string
	}
	var seeds []taskSeed
	rows, err := s.m.pg.Query(`
		SELECT id, COALESCE(NULLIF(name,''), NULLIF(goal,''), ''), status
		FROM tasks WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return ov, err
	}
	for rows.Next() {
		var sd taskSeed
		if err := rows.Scan(&sd.id, &sd.name, &sd.status); err != nil {
			continue
		}
		seeds = append(seeds, sd)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ov, err
	}

	log.Printf("[storage] 开始扫描 %d 个任务目录", len(seeds))

	results := make(chan storageTaskRow, len(seeds))
	sem := make(chan struct{}, storageWalkWorkers)
	var wg sync.WaitGroup
	for _, sd := range seeds {
		wg.Add(1)
		go func(sd taskSeed) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			taskID := strconv.FormatInt(sd.id, 10)
			term := terminal[sd.id]
			act := active[sd.id]
			row := storageTaskRow{
				TaskID:        taskID,
				Name:          sd.name,
				Status:        sd.status,
				ActiveIntents: len(act),
				DoneIntents:   len(term),
				Running:       len(act) > 0,
				Reclaimable: map[string]int64{
					reclaimSource: 0, reclaimArchive: 0, reclaimCache: 0,
					reclaimScratch: 0, reclaimCoreDump: 0,
				},
			}
			dir := filepath.Join(s.m.dir, "tasks", taskID)
			if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
				// 整个任务目录扫一遍拿到总占用与最后写入（页面要展示），
				// 可回收项覆盖已结束意图 + 非规范自建子目录（排除活跃意图和证据目录）。
				sc := scanWorkspaceDir(dir, cacheCutoff, repoCutoff)
				row.TotalBytes = sc.Total
				row.LastWrite = sc.LastWrite
				for _, it := range filterReclaimableItems(dir, sc.Items, term, act) {
					row.Reclaimable[it.Category] += it.Bytes
					row.ReclaimBytes += it.Bytes
				}
			}
			results <- row
		}(sd)
	}
	go func() { wg.Wait(); close(results) }()

	for row := range results {
		ov.Tasks = append(ov.Tasks, row)
		ov.TasksBytes += row.TotalBytes
		// 第二段：每完成一个就发布一次。
		s.publishStorageScan(sortStorageTasks(ov))
	}

	ov = sortStorageTasks(ov)
	ov.ScannedAt = time.Now()
	log.Printf("[storage] 扫描完成：%d 个任务、%d 字节，可回收 %d 字节，用时 %s",
		len(ov.Tasks), ov.TasksBytes, storageReclaimTotal(ov), time.Since(started).Round(time.Millisecond))
	return ov, nil
}

// storageReclaimTotal 汇总所有任务的可回收字节，只用于日志。
func storageReclaimTotal(ov storageOverview) int64 {
	var total int64
	for _, t := range ov.Tasks {
		total += t.ReclaimBytes
	}
	return total
}

// storageSettingsRequest 是 POST /api/storage/settings 的请求体。
// 两个字段都可空：只改一个不必把另一个也传上来。
type storageSettingsRequest struct {
	CacheHours *float64 `json:"cache_hours"`
	MinFreeMB  *int     `json:"min_free_mb"`
	// 意图收敛：record = 只记录不删（默认），delete = 记录完就整片删。
	CleanupMode                   *string `json:"cleanup_mode"`
	CleanupDelaySeconds           *int    `json:"cleanup_delay_seconds"`
	RecordRetentionDays           *int    `json:"record_retention_days"`
	WorkerTranscriptRetentionDays *int    `json:"worker_transcript_retention_days"`
}

// storageSaveSettings 调自动清理的两个参数。
//
// 改完即时生效：startWorkspaceRetention 每轮都会重新读一次设置，不需要重启。
// 上限取得很宽（30 天 / 1 TB 的阈值），只是为了挡住明显的手滑，不是在替用户
// 做决定；真正的语义开关是 0 —— CacheHours=0 关掉自动清理，MinFreeMB=0 关掉
// 紧急模式。
func (s *Server) storageSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body storageSettingsRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	if body.CacheHours == nil && body.MinFreeMB == nil &&
		body.CleanupMode == nil && body.CleanupDelaySeconds == nil &&
		body.RecordRetentionDays == nil && body.WorkerTranscriptRetentionDays == nil {
		writeErr(w, 400, "至少要给一个要修改的参数")
		return
	}
	if body.CacheHours != nil {
		if math.IsNaN(*body.CacheHours) || math.IsInf(*body.CacheHours, 0) ||
			*body.CacheHours < 0 || *body.CacheHours > 24*30 {
			writeErr(w, 400, "cache_hours 必须在 0..720 之间（支持小数，如 0.5；0 = 关闭自动清理）")
			return
		}
		if err := s.m.SetWorkspaceCacheHours(*body.CacheHours); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if body.MinFreeMB != nil {
		if *body.MinFreeMB < 0 || *body.MinFreeMB > 1<<20 {
			writeErr(w, 400, "min_free_mb 必须在 0..1048576 之间（0 = 关闭紧急模式）")
			return
		}
		if err := s.m.SetWorkspaceMinFreeMB(*body.MinFreeMB); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if body.CleanupMode != nil {
		mode := strings.TrimSpace(*body.CleanupMode)
		if mode != cleanupModeRecord && mode != cleanupModeDelete {
			writeErr(w, 400, "cleanup_mode 只能是 record（只记录）或 delete（记录后删除）")
			return
		}
		if err := s.m.SetCleanupMode(mode); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if body.CleanupDelaySeconds != nil {
		if *body.CleanupDelaySeconds < 0 || *body.CleanupDelaySeconds > 86400 {
			writeErr(w, 400, "cleanup_delay_seconds 必须在 0..86400 之间")
			return
		}
		if err := s.m.SetCleanupDelay(*body.CleanupDelaySeconds); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if body.RecordRetentionDays != nil {
		if *body.RecordRetentionDays < 0 || *body.RecordRetentionDays > 3650 {
			writeErr(w, 400, "record_retention_days 必须在 0..3650 之间（0 = 永久保留）")
			return
		}
		if err := s.m.SetRecordRetentionDays(*body.RecordRetentionDays); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if body.WorkerTranscriptRetentionDays != nil {
		if *body.WorkerTranscriptRetentionDays < 0 || *body.WorkerTranscriptRetentionDays > 3650 {
			writeErr(w, 400, "worker_transcript_retention_days 必须在 0..3650 之间（0 = 永久保留）")
			return
		}
		if err := s.m.SetWorkerTranscriptRetentionDays(*body.WorkerTranscriptRetentionDays); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	// 窗口变了，缓存里的「可回收」数字是按旧窗口算的，作废重扫。
	s.storage.mu.Lock()
	s.storage.at = time.Time{}
	s.storage.mu.Unlock()
	// 切到 delete 模式时立刻在后台补删一轮已记录但未删的老工作区，不用干等下一轮 10 分钟定时器。
	if body.CleanupMode != nil && s.m.cleanupMode() == cleanupModeDelete {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			if pd, pfreed, perr := s.m.purgeRecordedWorkspaces(ctx, 5000); perr != nil {
				log.Printf("[intent-converge] 切换模式后补删失败: %v", perr)
			} else if pd > 0 {
				log.Printf("[intent-converge] 切换 delete 模式后补删 %d 个已记录工作区，释放 %.1f MB",
					pd, float64(pfreed)/1048576)
			}
		}()
	}
	log.Printf("[storage] 自动清理参数已更新：窗口 %gh，紧急阈值 %d MB，收敛模式 %s，收敛延迟 %ds",
		s.m.workspaceCacheHours(), s.m.workspaceMinFreeMB(), s.m.cleanupMode(), int(s.m.cleanupDelay()/time.Second))
	writeJSON(w, 200, map[string]any{
		"cache_hours":                      s.m.workspaceCacheHours(),
		"min_free_mb":                      s.m.workspaceMinFreeMB(),
		"cleanup_mode":                     s.m.cleanupMode(),
		"cleanup_delay_seconds":            int(s.m.cleanupDelay() / time.Second),
		"record_retention_days":            s.m.recordRetentionDays(),
		"worker_transcript_retention_days": s.m.workerTranscriptRetentionDays(),
	})
}

// storageQuickCleanRequest 是 POST /api/storage/quick-clean 的请求体。
//
// 这是「盘快满了，先给我腾出来」的那条路：不等任务级选择、不等例行窗口，
// 直接对**已结束意图**里的派生目录下手。保留 cmd-output / screenshots /
// artifacts / releases —— 那些是证据，派生目录才是能重建的东西。
type storageQuickCleanRequest struct {
	DryRun      bool `json:"dry_run"`
	IdleMinutes int  `json:"idle_minutes"`
}

type storageQuickCleanReport struct {
	DryRun  bool     `json:"dry_run"`
	Freed   int64    `json:"freed"`
	Dirs    int      `json:"dirs"`
	Busy    int      `json:"busy"`    // 窗口内有写入，跳过
	Paths   []string `json:"paths"`   // 抽查，最多 storageReclaimPathLimit 条
	Minutes int      `json:"minutes"` // 本次用的静默期
}

// derivedWorkspaceDir 判断目录名是否属于「派生目录」——能重建、可删。
// 与自动清理共用同一份名字表（含 work/、repos/、downloads/），避免两套判定分叉。
func derivedWorkspaceDir(name string) bool {
	return workspaceRepoNames[name] || workspaceScratchNames[name] ||
		workspaceCacheNames[name] || workspaceWorkNames[name] ||
		strings.HasSuffix(name, "_layers")
}

// storageQuickClean 对已结束意图做一次手动瘦身。
func (s *Server) storageQuickClean(w http.ResponseWriter, r *http.Request) {
	var body storageQuickCleanRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	minutes := body.IdleMinutes
	if minutes <= 0 {
		minutes = 10
	}
	if minutes > 24*60 {
		minutes = 24 * 60
	}

	terminal, active, err := s.storageIntentSets()
	if err != nil {
		writeErr(w, 500, "读取意图状态失败: "+err.Error())
		return
	}
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute)
	report := storageQuickCleanReport{DryRun: body.DryRun, Paths: []string{}, Minutes: minutes}

	tasksRoot := filepath.Join(s.m.dir, "tasks")
	taskEntries, _ := os.ReadDir(tasksRoot)
	for _, te := range taskEntries {
		if !te.IsDir() || !isAllDigits(te.Name()) {
			continue
		}
		taskID, _ := strconv.ParseInt(te.Name(), 10, 64)
		term := terminal[taskID]
		act := active[taskID]
		taskDir := filepath.Join(tasksRoot, te.Name())
		subEntries, _ := os.ReadDir(taskDir)
		for _, se := range subEntries {
			if !se.IsDir() {
				continue
			}
			subName := se.Name()
			// 保护证据目录与正在跑的意图；标准数字意图只允许动已结束的，
			// 非规范自建子目录（如 irelease / igitfull）走静默期保护。
			if workspaceKeepDirs[subName] || subName == "output" || act[subName] {
				continue
			}
			if isCanonicalIntentDir(subName) && !term[subName] {
				continue
			}
			root := filepath.Join(taskDir, subName)
			// 只看工作子目录下三层：clones/<repo>、downloads/、repos/、extract/<name>、work/ 都在此层内。
			_ = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || !d.IsDir() {
					return nil
				}
				if p == root {
					return nil
				}
				if workspaceKeepDirs[d.Name()] {
					return filepath.SkipDir
				}
				rel, relErr := filepath.Rel(root, p)
				if relErr != nil {
					return nil
				}
				if strings.Count(rel, string(os.PathSeparator)) > 2 {
					return filepath.SkipDir
				}
				if !derivedWorkspaceDir(d.Name()) {
					return nil
				}
				if dirIdleSince(p, cutoff) {
					cat, _ := classifyWorkspaceDir(d.Name(), false)
					if cat == reclaimScratch && dirContainsDataFiles(p) {
						// 目录里有下载的表格/JSON等目标数据：不能整片删，
						// 只回收数据文件之外的缓存内容，数据留在原路径。
						items := scanScratchPreservingData(p, cat, cutoff)
						var sz int64
						for _, it := range items {
							sz += it.Bytes
						}
						if !body.DryRun {
							applyWorkspaceReclaim(items)
						}
						if len(items) > 0 {
							report.Dirs++
							report.Freed += sz
							for _, it := range items {
								if len(report.Paths) >= storageReclaimPathLimit {
									break
								}
								report.Paths = append(report.Paths, it.Path)
							}
						}
						return filepath.SkipDir
					}
					sz := pathSize(p)
					if !body.DryRun {
						if err := os.RemoveAll(p); err != nil {
							log.Printf("[storage] 快速清理 %s 失败: %v", p, err)
							return filepath.SkipDir
						}
					}
					report.Dirs++
					report.Freed += sz
					if len(report.Paths) < storageReclaimPathLimit {
						report.Paths = append(report.Paths, p)
					}
					return filepath.SkipDir
				}
				// 集合型目录（work/、repos/、clones/、downloads/）里部分子项活跃时，
				// 单独清掉其余已经过静默期的子项，而不是整棵跳过。
				if isWorkspaceContainerDir(d.Name()) {
					children, readErr := os.ReadDir(p)
					if readErr == nil {
						for _, child := range children {
							if workspaceKeepDirs[child.Name()] {
								continue
							}
							cp := filepath.Join(p, child.Name())
							if child.IsDir() {
								cIdle, cSize, _ := dirIdleAndSize(cp, cutoff)
								if !cIdle {
									report.Busy++
									continue
								}
								if cSize == 0 {
									if cInfo, ierr := child.Info(); ierr != nil || cInfo.ModTime().After(cutoff) {
										report.Busy++
										continue
									}
								}
								if dirContainsDataFiles(cp) && !isRebuildableDirName(child.Name()) && !isSourceCopyDir(cp) {
									items := scanScratchPreservingData(cp, reclaimScratch, cutoff)
									var sz int64
									for _, it := range items {
										sz += it.Bytes
									}
									if !body.DryRun {
										applyWorkspaceReclaim(items)
									}
									if len(items) > 0 {
										report.Dirs++
										report.Freed += sz
										for _, it := range items {
											if len(report.Paths) >= storageReclaimPathLimit {
												break
											}
											report.Paths = append(report.Paths, it.Path)
										}
									}
									continue
								}
								if !body.DryRun {
									if err := os.RemoveAll(cp); err != nil {
										log.Printf("[storage] 快速清理 %s 失败: %v", cp, err)
										continue
									}
								}
								report.Dirs++
								report.Freed += cSize
								if len(report.Paths) < storageReclaimPathLimit {
									report.Paths = append(report.Paths, cp)
								}
							} else {
								if isWorkspaceDataFile(child.Name()) {
									continue // 目标数据：不删
								}
								cInfo, ierr := child.Info()
								if ierr != nil || !cInfo.Mode().IsRegular() {
									continue
								}
								if cInfo.ModTime().After(cutoff) {
									report.Busy++
									continue
								}
								if !body.DryRun {
									if err := os.Remove(cp); err != nil {
										log.Printf("[storage] 快速清理 %s 失败: %v", cp, err)
										continue
									}
								}
								report.Dirs++
								report.Freed += cInfo.Size()
								if len(report.Paths) < storageReclaimPathLimit {
									report.Paths = append(report.Paths, cp)
								}
							}
						}
					}
					return filepath.SkipDir
				}
				report.Busy++
				return filepath.SkipDir
			})
		}
	}

	if !body.DryRun {
		log.Printf("[storage] 快速清理：%d 个目录，释放 %.1f MB，跳过 %d 个忙碌目录（静默期 %d 分钟）",
			report.Dirs, float64(report.Freed)/1048576, report.Busy, minutes)
		s.storage.mu.Lock()
		s.storage.at = time.Time{}
		s.storage.mu.Unlock()
	}
	writeJSON(w, 200, report)
}

// storageReclaimRequest 是 POST /api/storage/reclaim 的请求体。
type storageReclaimRequest struct {
	TaskIDs    []string `json:"task_ids"`
	Categories []string `json:"categories"`
	// IgnoreIdle 忽略静默期：已结束意图里刚写完不久的东西也一并清掉。
	// 只作用于已结束意图（不会再有人写），所以不会踩到正在跑的工作区。
	IgnoreIdle bool `json:"ignore_idle"`
	DryRun     bool `json:"dry_run"`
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

// storageReclaim 按任务删掉已结束意图里的可回收内容，返回逐任务报告。
//
// 安全边界不靠「任务是不是在跑」这种粗判断，而是靠范围本身：只有
// i<intent> 且该意图已结束才在清单里。因此一个正在跑的任务也可以清理 ——
// 它跑了几十个意图，绝大部分早就结束了，它们的工作区不会再被写。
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

	_, _, cacheCutoff, repoCutoff := s.storageWindow(body.IgnoreIdle)
	terminal, active, err := s.storageIntentSets()
	if err != nil {
		writeErr(w, 500, "读取意图状态失败: "+err.Error())
		return
	}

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
		id, _ := strconv.ParseInt(taskID, 10, 64)
		term := terminal[id]
		act := active[id]
		dir := filepath.Join(s.m.dir, "tasks", taskID)
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			entry.Skipped = "工作区不存在"
			report.Tasks = append(report.Tasks, entry)
			continue
		}

		sc := scanWorkspaceDir(dir, cacheCutoff, repoCutoff)
		var items []workspaceReclaimItem
		for _, it := range filterReclaimableItems(dir, sc.Items, term, act) {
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

		var planned int64
		for _, it := range items {
			entry.ByCategory[it.Category] += it.Bytes
			planned += it.Bytes
		}
		if body.DryRun {
			entry.Freed = planned
		} else {
			freed, _ := applyWorkspaceReclaim(items)
			entry.Freed = freed
			log.Printf("[storage] 人工清理任务 #%s：%d 项，释放 %.1f MB（ignore_idle=%v）",
				taskID, len(items), float64(freed)/1048576, body.IgnoreIdle)
		}
		entry.Items = len(items)
		for _, it := range items {
			if len(entry.Paths) >= storageReclaimPathLimit {
				break
			}
			entry.Paths = append(entry.Paths, it.Path)
		}
		report.Freed += entry.Freed
		report.Items += len(items)
		report.Tasks = append(report.Tasks, entry)
	}

	if !body.DryRun {
		// 缓存里的数字已经过期，下一次打开页面重新扫。
		s.storage.mu.Lock()
		s.storage.at = time.Time{}
		s.storage.mu.Unlock()
	}
	writeJSON(w, 200, report)
}
