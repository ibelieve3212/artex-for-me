package server

import (
	"context"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 任务工作区的自动回收。
//
// 背景：每个 worker 意图有自己的工作目录 data/tasks/<taskID>/i<intentID>，
// agent 被要求把一切中间产物写在那里。问题是这些目录只增不减 —— 克隆的仓库、
// 解出来的 node_modules、拉下来的镜像层、git 打包对象全会一直留在盘上。
// 2026-12 那次 29 个任务并发跑了几天，工作区涨到 32 GB，把 59 GB 的盘吃到 93%。
//
// 这里做的是自动兜底：对【已结束】的意图目录，删掉"一条命令就能重新拿回来"的东西，
// 留下真正的产出。
//
// 安全边界：
//  1. 只动终态意图（done/blocked/exhausted/stopped）。open/running
//     一个字节都不碰 —— 那是正在干活的工作区。
//  2. 只删白名单目标，且只在它们能重新获取时：
//     git 打包对象、裸仓库、源码副本、node_modules、镜像层、playwright 浏览器、
//     下载来的压缩包、core dump，以及解包/构建摊开的过程目录（rootfs、extract、
//     cft、patches、build、dist、work）。
//     artifacts / releases 整棵保留 —— 那是证据，不是零件。
//     cmd-output / screenshots / 报告 / 脚本 / 抓到的响应体一概不碰。
//  3. 目录里在保留窗口内还有写入就整体跳过（可能 agent 又回来用了）。
//  4. 保留小时数 = 0（默认值）时整个功能关闭。
//  5. tasks/ 下「库里已经没有任务」的整片目录走单独一条清扫路径：上面的逻辑
//     是 DB 驱动的，任务行没了就再没人认领这些目录（见 purgeOrphanTaskDirs）。
//
// 迭代目录本身永远不删，只清里面的缓存子目录 —— agent 引用过的路径依然有效。

const (
	// settingWorkspaceCacheHours 是已结束迭代里缓存内容的保留窗口。
	// 0 = 关闭自动清理。
	settingWorkspaceCacheHours = "tasks.cache_retention_hours"

	// 默认 6 小时：跑完的意图过了 6 小时基本不会再被翻，缓存可以清。
	defaultWorkspaceCacheHours = 6

	// settingWorkspaceMinFreeMB 是「低于这么多 MB 就进紧急模式」的阈值。
	// 0 = 关闭紧急模式（只按正常保留窗口清理）。
	settingWorkspaceMinFreeMB = "tasks.min_free_mb"

	// 默认 5GB：提前在 5GB 余量时进入紧急回收，避免批量 git clone 在几分钟内把盘写穿。
	defaultWorkspaceMinFreeMB = 5000

	// settingWorkspaceExtraCaches 是 dataDir 之外的缓存目录（逗号分隔）。
	// XDG_CACHE_HOME 下的 pip/npm 会自动带上，这里用于部署专属路径。
	settingWorkspaceExtraCaches = "tasks.extra_cache_dirs"

	// emergencyWindow 是紧急模式下的保留窗口：磁盘快满时，把保留窗口
	// 放宽成「10 分钟没动过」，先把盘救回来（包含 work/、repos/、downloads/）。
	emergencyWindow = 10 * time.Minute

	// criticalEmergencyWindow 是磁盘跌破红线（<3GiB 或 >=92%）时的极速回收窗口（2 分钟），
	// 用于在脚本短时间高速 git clone 时抢在 100% 之前滚掉刚扫完的仓库。
	criticalEmergencyWindow = 2 * time.Minute

	// settingWorkerTranscriptDays 控制过期的 worker 一次性明细 JSONL（exp*-worker-i*.jsonl）
	// 的保留天数。0 = 关闭（默认关闭，不删任何 transcript）；main/planner/conv 永不自动删。
	settingWorkerTranscriptDays = "tasks.worker_transcript_retention_days"

	// settingSideSnapshotHours 控制已终态意图的旁路会话快照（side_question_sessions）
	// 在意图结束多少小时后清理（仅限从未有过旁路提问记录的会话；有提问的保留）。
	// 0 = 关闭。默认 24 小时。
	settingSideSnapshotHours          = "tasks.side_snapshot_retention_hours"
	defaultSideSnapshotRetentionHours = 24

	// settingInterceptRetentionDays 控制 intercept_pending 中已裁决记录（status <> 'pending'）
	// 的保留天数。待审批记录（pending）永不自动删。0 = 关闭。默认 30 天。
	settingInterceptRetentionDays = "tasks.intercept_retention_days"
	defaultInterceptRetentionDays = 30

	// settingServerLogsRetentionDays / settingServerLogsMaxRows 控制 server_logs 表的保留天数与行数封顶。
	// 天数默认 14 天，行数默认 100000 条（任一设 0 表示不按该维度限制；都为 0 = 关闭）。
	settingServerLogsRetentionDays = "tasks.server_logs_retention_days"
	defaultServerLogsRetentionDays = 14
	settingServerLogsMaxRows       = "tasks.server_logs_max_rows"
	defaultServerLogsMaxRows       = 100000

	// settingToolUsageRetentionDays 控制 tool_usage 账本的保留天数。0 = 关闭。默认 30 天。
	settingToolUsageRetentionDays = "tasks.tool_usage_retention_days"
	defaultToolUsageRetentionDays = 30

	// 每 5 分钟扫一次。候选集已由 completed_at 在 SQL 里筛过，
	// 频率更高才能在脚本狂 clone 时及时把已完成子目录滚掉。
	workspaceRetentionInterval = 5 * time.Minute

	// workspaceTmpMinBytes 是 /tmp 下自动清理超龄大临时文件的体积下限（32 MB）。
	workspaceTmpMinBytes = 32 << 20

	// workspaceRepoMinHours 保留符号以兼容，实际窗口直接遵循用户配置的 cache_retention_hours。
	workspaceRepoMinHours = 24
)

// isWorkspaceContainerDir 判断是否为「集合型工作目录」：里面常按仓库/包分多个子目录
// 持续写入（如 work/<repo>、repos/<repo>、downloads/<pkg>）。
// 这类目录采用**子项级静默判定**：整体静默时整目录删除；有某个子项正在写时，
// 其余已经过静默期的子项照样单独回收，避免「第 26 个在写导致前 25 个永远清不掉」。
func isWorkspaceContainerDir(name string) bool {
	return workspaceRepoNames[name] || workspaceWorkNames[name] || name == "downloads" || name == "download"
}

// workspaceCacheNames 是按名字匹配的缓存目录。命中即整体删除。
//
// 全部满足"一条命令重建"：
//
//	node_modules      → npm install / yarn
//	layers / blobs    → docker pull
//	playwright-browsers → npx playwright install
//	*_layers          → 同上（部分工具用这个命名）
//
// clones / mirrors / repos 走更长的宽限期，单独处理。
var workspaceCacheNames = map[string]bool{
	"node_modules":        true,
	"layers":              true,
	"blobs":               true,
	"playwright-browsers": true,
}

// workspaceRepoNames 是整份源码副本，按更长的宽限期处理。
var workspaceRepoNames = map[string]bool{
	"clones":     true,
	"git-clone":  true,
	"mirrors":    true,
	"og_repos":   true,
	"repos":      true,
	"repo-cache": true,
}

// workspaceArchiveSuffixes 是「下载下来的、一条命令就能重新拿回来」的压缩包。
// 宿主机的 gc-redownloadable.sh 一直清这一类（artifacts/ releases/ 下的除外），
// Go 侧原先漏了 —— 补上之后两套实现的行为才一致，不用再靠宿主脚本兜底。
//
// .7z / .rar / .xz / .zst 是后来补的：攻防任务里下载的安装包、固件包、
// 样本包大量用这几种格式，之前只认 .tar.* / .zip，等于漏了一整类。
var workspaceArchiveSuffixes = []string{
	".tar.gz", ".tar.xz", ".tar.bz2", ".tar.zst", ".tgz", ".tbz2", ".tzst",
	".zip", ".7z", ".rar", ".xz", ".zst",
}

// workspaceKeepDirs 下的压缩包可能是目标证据（下载到的样本、发布包），
// 与宿主脚本的 artifacts/releases 例外保持一致，一律保留。
// 注意这条保护对目录同样生效：artifacts/rootfs 这种同名目录也不动。
var workspaceKeepDirs = map[string]bool{"artifacts": true, "releases": true}

// workspaceDataSuffixes 是「目标数据」文件：下载/导出的表格、结构化数据、数据库等。
// 它们不是一条命令就能重建的缓存 —— 删了其他 worker 就再也拿不到原文。
// 自动清理、手动快速清理和意图收敛的 delete 模式都不能碰它们。
var workspaceDataSuffixes = []string{
	".csv", ".tsv", ".xlsx", ".xls", ".ods",
	".json", ".jsonl", ".ndjson",
	".xml", ".sqlite", ".sqlite3", ".db", ".parquet",
}

// isWorkspaceDataFile 判断文件名是否是必须保留的目标数据（大小写不敏感）。
func isWorkspaceDataFile(name string) bool {
	lower := strings.ToLower(name)
	for _, suf := range workspaceDataSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// isRebuildableDirName 判断目录名是否是「整棵可重建」的源码副本/缓存目录。
// 这些目录里的 *.json（package.json 之类）是依赖清单，不是目标数据，
// 不能因为里面有几个 json 就把整棵目录留下来。
func isRebuildableDirName(name string) bool {
	return workspaceCacheNames[name] || workspaceRepoNames[name] || strings.HasSuffix(name, "_layers")
}

// isSourceCopyDir 判断目录是不是一份源码副本（git 克隆下来的）。
// 源码里的 json/csv 是项目自带的文件，不是下载到的目标数据。
func isSourceCopyDir(p string) bool {
	_, err := os.Stat(filepath.Join(p, ".git"))
	return err == nil
}

// dirContainsDataFiles 判断子树里有没有要保留的目标数据文件。
// 检查时跳过源码副本和缓存目录：它们整棵可重建，里面的 json 不算证据。
func dirContainsDataFiles(root string) bool {
	if isSourceCopyDir(root) {
		return false
	}
	found := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (isRebuildableDirName(d.Name()) || isSourceCopyDir(p)) {
				return fs.SkipDir
			}
			return nil
		}
		if isWorkspaceDataFile(d.Name()) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// scanScratchPreservingData 对「含数据文件的派生目录」逐项生成可回收清单：
// 数据文件（以及包着它们的目录）保留，其余可重建内容照常回收。
// 目录本身不删 —— 数据文件还在里面，别的 worker 要按原路径读。
func scanScratchPreservingData(root, category string, cutoff time.Time) []workspaceReclaimItem {
	var items []workspaceReclaimItem
	var walk func(dir string)
	walk = func(dir string) {
		children, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ch := range children {
			cp := filepath.Join(dir, ch.Name())
			name := ch.Name()
			if ch.IsDir() {
				if workspaceKeepDirs[name] {
					continue // 证据目录整棵保留
				}
				if isRebuildableDirName(name) || isSourceCopyDir(cp) {
					// 嵌套的源码副本 / 缓存目录：整棵可重建，直接进清单
					if idle, size, _ := dirIdleAndSize(cp, cutoff); idle {
						items = append(items, workspaceReclaimItem{Path: cp, Category: category, Bytes: size})
					}
					continue
				}
				if dirContainsDataFiles(cp) {
					walk(cp)
					continue
				}
				if idle, size, _ := dirIdleAndSize(cp, cutoff); idle {
					items = append(items, workspaceReclaimItem{Path: cp, Category: category, Bytes: size})
				}
				continue
			}
			if isWorkspaceDataFile(name) {
				continue
			}
			info, ierr := ch.Info()
			if ierr != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
				continue
			}
			cat := category
			if isWorkspaceArchive(name) {
				cat = reclaimArchive
			} else if isCoreDump(name, info) {
				cat = reclaimCoreDump
			}
			items = append(items, workspaceReclaimItem{Path: cp, Category: cat, Bytes: info.Size(), File: true})
		}
	}
	walk(root)
	return items
}

// workspaceScratchNames 是干活时摊开一地的「零件」目录：解包出来的 rootfs、
// 拆开的安装包、补丁工作区、构建产物、临时目录。
//
// 它们不是产出（产出在 artifacts / releases），留着只是占盘，而且原包还在、
// 一条命令就能重新解一遍。命中即整片删除，但走的是同一个静默期。
var workspaceScratchNames = map[string]bool{
	"rootfs":    true,
	"extract":   true,
	"cft":       true,
	"patches":   true,
	"build":     true,
	"dist":      true,
	"_build":    true,
	"tmp":       true,
	".tmp":      true,
	"downloads": true,
	"download":  true,
}

// workspaceWorkNames 是 agent 的干活目录。它比纯缓存更接近产出 ——
// 有人会把报告、脚本直接写在 work/ 里 —— 所以按源码副本的 24 小时窗口处理，
// 不跟缓存一起 6 小时就抹掉。
var workspaceWorkNames = map[string]bool{"work": true}

// coreDumpMinBytes 是认 core dump 的体积下限。真正的崩溃转储是整个进程
// 地址空间，动辄几百 MB；16 MB 以下更可能是某个工具的配置或样本，名字
// 碰巧叫 core，不该按转储删掉。
const coreDumpMinBytes = 16 << 20

// isCoreDump 认三种写法：core、core.<pid>、<name>.core。
// 只按文件名 + 体积判断，不看内容 —— 这里只做保守的启发式。
func isCoreDump(name string, info fs.FileInfo) bool {
	if info == nil || info.IsDir() || info.Size() < coreDumpMinBytes {
		return false
	}
	lower := strings.ToLower(name)
	if lower == "core" || strings.HasSuffix(lower, ".core") {
		return true
	}
	rest, ok := strings.CutPrefix(lower, "core.")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isWorkspaceArchive 判断文件名是否是压缩包（大小写不敏感）。
func isWorkspaceArchive(name string) bool {
	lower := strings.ToLower(name)
	for _, suf := range workspaceArchiveSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// pathHasDir 判断 p 相对 root 的路径里是否有名为 names 里的目录段。
func pathHasDir(root, p string, names map[string]bool) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	for _, seg := range strings.Split(rel, string(os.PathSeparator)) {
		if names[seg] {
			return true
		}
	}
	return false
}

// hoursToDuration 把小时数（支持 0.5 这样的小数）换算成 Duration。
// <=0 或非有限数一律返回 0。
func hoursToDuration(hours float64) time.Duration {
	if hours <= 0 || math.IsNaN(hours) || math.IsInf(hours, 0) {
		return 0
	}
	return time.Duration(math.Round(hours * float64(time.Hour)))
}

// workspaceCacheHours 读保留窗口（小时，支持如 0.5 这样的小数）。
// 读不到 / 非法 / 负数一律回落默认值。
func (m *Manager) workspaceCacheHours() float64 {
	if m == nil || m.pg == nil {
		return defaultWorkspaceCacheHours
	}
	v, ok, err := m.pg.GetSetting(settingWorkspaceCacheHours)
	if err != nil || !ok {
		return defaultWorkspaceCacheHours
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return defaultWorkspaceCacheHours
	}
	return n
}

// SetWorkspaceCacheHours 写保留窗口（小时，支持小数；0 = 关闭）。给设置页/命令行用。
func (m *Manager) SetWorkspaceCacheHours(hours float64) error {
	if hours < 0 || math.IsNaN(hours) || math.IsInf(hours, 0) {
		hours = 0
	}
	// 最多保留两位小数，既支持 0.5 / 0.25，又避免浮点尾数 0.30000000000000004 落库。
	hours = math.Round(hours*100) / 100
	return m.pg.SetSetting(settingWorkspaceCacheHours, strconv.FormatFloat(hours, 'f', -1, 64))
}

// workspaceMinFreeMB 读紧急模式的磁盘阈值（MB）。0 = 关闭紧急模式。
func (m *Manager) workspaceMinFreeMB() int {
	if m == nil || m.pg == nil {
		return defaultWorkspaceMinFreeMB
	}
	v, ok, err := m.pg.GetSetting(settingWorkspaceMinFreeMB)
	if err != nil || !ok {
		return defaultWorkspaceMinFreeMB
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultWorkspaceMinFreeMB
	}
	return n
}

// SetWorkspaceMinFreeMB 写紧急模式的磁盘阈值（MB，0 = 关闭紧急模式）。
//
// 自动清理每轮重新读一次设置，所以改完即时生效、不用重启：下一轮
// startWorkspaceRetention 就会按新阈值决定要不要把窗口缩到 10 分钟。
func (m *Manager) SetWorkspaceMinFreeMB(mb int) error {
	if mb < 0 {
		mb = 0
	}
	return m.pg.SetSetting(settingWorkspaceMinFreeMB, strconv.Itoa(mb))
}

// retentionWindow 返回这一轮实际使用的保留窗口。
//
// 磁盘充裕 → 正常窗口（hours）。
// 可用空间低于 minFreeMB → 紧急窗口：把「6 小时没动过」放宽成「10 分钟没动过」。
// 读不到剩余空间（freeBytes<=0）时保守地按正常窗口走，不因为一次读取失败就
// 突然改成激进清理。
func retentionWindow(hours float64, freeBytes int64, minFreeMB int) time.Duration {
	normal := hoursToDuration(hours)
	if normal <= 0 {
		return 0
	}
	if minFreeMB <= 0 || freeBytes <= 0 {
		return normal
	}
	if freeBytes < int64(minFreeMB)*1024*1024 {
		if emergencyWindow < normal {
			return emergencyWindow
		}
	}
	return normal
}

// workspaceExtraCacheDirs 返回 dataDir 之外、但同样「一条命令就能重建」的缓存目录。
//
// 默认取 XDG_CACHE_HOME（或 ~/.cache）下的 pip / npm；设置项
// tasks.extra_cache_dirs 可追加部署专属路径（逗号分隔）。
//
// 刻意不包含 ms-playwright：那是浏览器二进制，broker 可能正在用，
// 删了要等重装。浏览器副本由 browser-guard 管，不归这里。
func (m *Manager) workspaceExtraCacheDirs() []string {
	var out []string
	base := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, ".cache")
		}
	}
	if base != "" {
		out = append(out,
			filepath.Join(base, "pip"),
			filepath.Join(base, "npm"),
			filepath.Join(base, "go-build"),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		// npm 实际把缓存写在 $HOME/.npm/{_cacache,_npx}，不在 XDG_CACHE_HOME/npm 下。
		out = append(out,
			filepath.Join(home, ".npm", "_cacache"),
			filepath.Join(home, ".npm", "_npx"),
		)
	}
	if m != nil && m.pg != nil {
		if v, ok, err := m.pg.GetSetting(settingWorkspaceExtraCaches); err == nil && ok {
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// safeExtraCacheDir 拒绝明显危险的路径：根目录、单层目录（/root、/tmp），
// 以及浏览器目录。这个函数存在的唯一目的，是让「设置写错」不至于变成
// 「删掉整个 /」。
func safeExtraCacheDir(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	clean := filepath.Clean(abs)
	if clean == string(os.PathSeparator) {
		return false
	}
	// 必须先剥掉卷名再数层级：Windows 上 "/root" 会被 Abs 解析成 "E:\root"，
	// 盘符后的反斜杠会让「两级目录」的检查失效（E:\root 看着像两级）。
	rest := strings.TrimPrefix(clean, filepath.VolumeName(clean))
	rest = strings.Trim(rest, string(os.PathSeparator))
	if rest == "" || !strings.Contains(rest, string(os.PathSeparator)) {
		return false // 至少两级，避免 /root、/home 这种整片目录
	}
	if filepath.Base(clean) == "ms-playwright" {
		return false
	}
	return true
}

// purgeExtraCacheDirs 清掉 dataDir 之外的包管理器缓存（整目录删掉，让它重建）。
// 用的是和工作区缓存同一个保留窗口。
func (m *Manager) purgeExtraCacheDirs(window time.Duration) (int, int64) {
	if window <= 0 {
		return 0, 0
	}
	cutoff := time.Now().Add(-window)
	var (
		n     int
		freed int64
	)
	for _, dir := range m.workspaceExtraCacheDirs() {
		if !safeExtraCacheDir(dir) {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if !dirIdleSince(dir, cutoff) {
			continue
		}
		sz := pathSize(dir)
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("[workspace-retention] 删缓存目录 %s 失败: %v", dir, err)
			continue
		}
		n++
		freed += sz
	}
	return n, freed
}

// startWorkspaceRetention 启动即清一次，之后每 5 分钟一次，并接入磁盘紧急触发钩子。
func (m *Manager) startWorkspaceRetention() {
	if m == nil || m.dir == "" {
		return
	}
	var cleanMu sync.Mutex
	clean := func(forceEmergency, criticalDisk bool) {
		if !cleanMu.TryLock() {
			return
		}
		defer cleanMu.Unlock()

		hours := m.workspaceCacheHours()
		if hours <= 0 {
			if !forceEmergency {
				return
			}
			hours = defaultWorkspaceCacheHours
		}
		// 磁盘紧张时把窗口缩短到 emergencyWindow；跌破红线（criticalDisk）时进一步缩短到 2 分钟。
		free, _ := diskFreeBytes(m.dir)
		window := retentionWindow(hours, free, m.workspaceMinFreeMB())
		if criticalDisk && (window <= 0 || criticalEmergencyWindow < window) {
			window = criticalEmergencyWindow
		} else if forceEmergency && (window <= 0 || emergencyWindow < window) {
			window = emergencyWindow
		}
		if window <= 0 {
			return
		}
		if window < hoursToDuration(hours) {
			log.Printf("[workspace-retention] 可用空间仅 %.0f MB，进入紧急模式（窗口 %v）",
				float64(free)/1048576, window)
		}
		n, freed, err := m.purgeIdleWorkspaceCaches(window)
		if err != nil {
			log.Printf("[workspace-retention] 清理失败: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个工作子目录的缓存，释放 %.1f MB（窗口 %v）",
				n, float64(freed)/1048576, window)
		}
		// dataDir 之外的包管理器缓存（pip/npm/go-build/部署自带），同一个窗口。
		if cn, cfreed := m.purgeExtraCacheDirs(window); cn > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个外部缓存目录，释放 %.1f MB",
				cn, float64(cfreed)/1048576)
		}
		// /tmp 下超龄大临时文件与残留 playwright profile 目录。
		if tn, tfreed := purgeStaleTmpFiles(os.TempDir(), window); tn > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个 /tmp 超龄临时条目，释放 %.1f MB",
				tn, float64(tfreed)/1048576)
		}
		// 可选：按天清理过期且主 Agent 不读的 worker 原始明细（exp*-worker-i*.jsonl）。
		// 默认 0 = 关闭；main / planner / conv 永不触碰，不影响历史任务复盘与对话。
		if wn, wfreed := m.purgeExpiredWorkerTranscripts(); wn > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个过期 worker transcript，释放 %.1f MB",
				wn, float64(wfreed)/1048576)
		}
		// tasks/ 下库里已经没有任务的整片目录。DB 驱动的路径永远碰不到它们。
		if on, ofreed, err := m.purgeOrphanTaskDirs(window); err != nil {
			log.Printf("[workspace-retention] 清理孤儿任务目录失败: %v", err)
		} else if on > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个孤儿任务目录，释放 %.1f MB",
				on, float64(ofreed)/1048576)
		}
		// 已终态意图的旁路会话快照（从未有过旁路提问的）：side_question_sessions 的
		// 完整会话 JSONB 线上可占数 GB，意图收工后没人再续写，清掉给 PG 减负。
		m.purgeTerminalSideSnapshots(context.Background())
		// 辅助账本/审计表保留期清理（intercept_pending 已裁决行、server_logs、tool_usage），
		// 防止长期运行下 PG 体积线性膨胀；每小时跑一次即可。
		m.purgeAuxDBTables(context.Background())
	}
	sysPressure.RegisterDiskEmergencyHook(func(critical bool) {
		clean(true, critical)
	})
	clean(false, false)
	go func() {
		t := time.NewTicker(workspaceRetentionInterval)
		defer t.Stop()
		for range t.C {
			clean(false, false)
		}
	}()
}

// sideSnapshotRetentionHours 读取已终态意图旁路快照的保留小时数（0 = 关闭）。
// 读不到 / 非法时回落默认 24 小时。
func (m *Manager) sideSnapshotRetentionHours() int {
	if m == nil || m.pg == nil {
		return defaultSideSnapshotRetentionHours
	}
	v, ok, err := m.pg.GetSetting(settingSideSnapshotHours)
	if err != nil || !ok {
		return defaultSideSnapshotRetentionHours
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultSideSnapshotRetentionHours
	}
	return n
}

// purgeTerminalSideSnapshots 清理已终态意图且从未有过旁路提问的会话快照，
// 释放 side_question_sessions 里堆积的 JSONB（线上可占数 GB）。返回清理行数。
func (m *Manager) purgeTerminalSideSnapshots(ctx context.Context) int64 {
	hours := m.sideSnapshotRetentionHours()
	if hours <= 0 || m == nil || m.pg == nil {
		return 0
	}
	n, err := m.pg.PruneTerminalSideSnapshots(ctx, time.Now().Add(-time.Duration(hours)*time.Hour))
	if err != nil {
		log.Printf("[workspace-retention] 清理终态意图旁路快照失败: %v", err)
		return 0
	}
	if n > 0 {
		log.Printf("[workspace-retention] 已清理 %d 个终态意图的旁路会话快照（保留 %dh 以上、且从未有过旁路提问的）", n, hours)
	}
	return n
}

func (m *Manager) readRetentionInt(key string, def int) int {
	if m == nil || m.pg == nil {
		return def
	}
	v, ok, err := m.pg.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return def
	}
	return n
}

var (
	auxDBPruneMu   sync.Mutex
	auxDBPruneLast time.Time
)

const auxDBPruneInterval = time.Hour

// purgeAuxDBTables 按保留策略清理 intercept_pending（仅已裁决行）、server_logs 和 tool_usage，
// 控制辅助表体积不随时间无限膨胀。节流为最多每小时执行一次。
func (m *Manager) purgeAuxDBTables(ctx context.Context) {
	if m == nil || m.pg == nil {
		return
	}
	auxDBPruneMu.Lock()
	if !auxDBPruneLast.IsZero() && time.Since(auxDBPruneLast) < auxDBPruneInterval {
		auxDBPruneMu.Unlock()
		return
	}
	auxDBPruneLast = time.Now()
	auxDBPruneMu.Unlock()

	now := time.Now()
	if days := m.readRetentionInt(settingInterceptRetentionDays, defaultInterceptRetentionDays); days > 0 {
		if n, err := m.pg.PruneDecidedIntercepts(ctx, now.AddDate(0, 0, -days)); err != nil {
			log.Printf("[workspace-retention] 清理过期拦截记录失败: %v", err)
		} else if n > 0 {
			log.Printf("[workspace-retention] 已清理 %d 条已裁决的拦截记录（超过 %d 天）", n, days)
		}
	}
	logDays := m.readRetentionInt(settingServerLogsRetentionDays, defaultServerLogsRetentionDays)
	logMax := m.readRetentionInt(settingServerLogsMaxRows, defaultServerLogsMaxRows)
	if logDays > 0 || logMax > 0 {
		var before time.Time
		if logDays > 0 {
			before = now.AddDate(0, 0, -logDays)
		}
		if n, err := m.pg.PruneServerLogs(ctx, before, logMax); err != nil {
			log.Printf("[workspace-retention] 清理过期服务日志失败: %v", err)
		} else if n > 0 {
			log.Printf("[workspace-retention] 已清理 %d 条过期/超额服务日志（保留 %d 天 / 最多 %d 条）", n, logDays, logMax)
		}
	}
	if days := m.readRetentionInt(settingToolUsageRetentionDays, defaultToolUsageRetentionDays); days > 0 {
		if n, err := m.pg.PruneToolUsage(ctx, now.AddDate(0, 0, -days)); err != nil {
			log.Printf("[workspace-retention] 清理过期工具调用统计失败: %v", err)
		} else if n > 0 {
			log.Printf("[workspace-retention] 已清理 %d 条过期工具调用记录（超过 %d 天）", n, days)
		}
	}
}

// workerTranscriptRetentionDays 读取过期 worker 原始明细的保留天数（0 = 永久保留，默认 0）。
func (m *Manager) workerTranscriptRetentionDays() int {
	if m == nil || m.pg == nil {
		return 0
	}
	v, ok, err := m.pg.GetSetting(settingWorkerTranscriptDays)
	if err != nil || !ok {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// SetWorkerTranscriptRetentionDays 设置过期 worker 原始明细的保留天数（0 = 关闭/永久保留）。
func (m *Manager) SetWorkerTranscriptRetentionDays(days int) error {
	if days < 0 {
		days = 0
	}
	return m.pg.SetSetting(settingWorkerTranscriptDays, strconv.Itoa(days))
}

// purgeExpiredWorkerTranscripts 清理超过保留天数且已静默的 worker 原始明细（exp<id>-worker-i<id>.jsonl
// 及其同名 sidechain 目录）。绝不动 main / planner / conv / btw 等任何主对话或报告记录。
func (m *Manager) purgeExpiredWorkerTranscripts() (int, int64) {
	days := m.workerTranscriptRetentionDays()
	if days <= 0 || m == nil || m.dir == "" {
		return 0, 0
	}
	return purgeExpiredWorkerTranscriptsInDir(filepath.Join(m.dir, "transcripts"), time.Now().AddDate(0, 0, -days))
}

func isWorkerIntentTranscriptName(name string) bool {
	base := strings.TrimSuffix(name, ".jsonl")
	if !strings.HasPrefix(base, "exp") {
		return false
	}
	idx := strings.Index(base, "-worker-i")
	if idx <= 3 {
		return false
	}
	expPart := base[3:idx]
	intentPart := base[idx+len("-worker-i"):]
	return isAllDigits(expPart) && isAllDigits(intentPart)
}

func purgeExpiredWorkerTranscriptsInDir(transcriptDir string, cutoff time.Time) (int, int64) {
	entries, err := os.ReadDir(transcriptDir)
	if err != nil {
		return 0, 0
	}
	var (
		n     int
		freed int64
	)
	for _, e := range entries {
		name := e.Name()
		if !isWorkerIntentTranscriptName(name) {
			continue
		}
		p := filepath.Join(transcriptDir, name)
		if e.IsDir() {
			idle, sz, _ := dirIdleAndSize(p, cutoff)
			if !idle {
				continue
			}
			if sz == 0 {
				if info, ierr := e.Info(); ierr != nil || info.ModTime().After(cutoff) {
					continue
				}
			}
			if err := os.RemoveAll(p); err != nil {
				continue
			}
			n++
			freed += sz
			continue
		}
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(p); err != nil {
			continue
		}
		n++
		freed += info.Size()
	}
	return n, freed
}

// purgeStaleTmpFiles 清理临时目录下：
//  1. 顶层体积 >= workspaceTmpMinBytes 且已过静默期的普通文件；
//  2. 残留且已过静默期的 `playwright_chromiumdev_profile-*` 临时浏览器目录。
func purgeStaleTmpFiles(tmpDir string, window time.Duration) (int, int64) {
	if tmpDir == "" || window <= 0 {
		return 0, 0
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return 0, 0
	}
	cutoff := time.Now().Add(-window)
	var (
		n     int
		freed int64
	)
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		p := filepath.Join(tmpDir, e.Name())
		if e.IsDir() {
			if !strings.HasPrefix(e.Name(), "playwright_chromiumdev_profile-") {
				continue
			}
			idle, sz, _ := dirIdleAndSize(p, cutoff)
			if !idle {
				continue
			}
			if sz == 0 {
				if info, ierr := e.Info(); ierr != nil || info.ModTime().After(cutoff) {
					continue
				}
			}
			if err := os.RemoveAll(p); err != nil {
				continue
			}
			n++
			freed += sz
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() < workspaceTmpMinBytes || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(p); err != nil {
			continue
		}
		n++
		freed += info.Size()
	}
	return n, freed
}

// workspaceIntent 是一个已结束意图的定位信息。
type workspaceIntent struct {
	taskID   int64
	intentID int64
}

// purgeIdleWorkspaceCaches 清理已结束意图目录以及 agent 自建非规范子目录里可再获取的缓存。
//
// window 是本轮使用的保留窗口：正常模式下由 tasks.cache_retention_hours
// 决定，磁盘告急时由 retentionWindow 缩短到 emergencyWindow。
// work/ 与 repos/ 直接遵循本轮 window（不再强锁 24 小时），避免几小时内克隆几十 GB
// 却因为 24h 硬锁眼睁睁看着磁盘写满。
//
// 返回 (清理了几个子目录, 释放字节数, error)。
// 数据库查询失败时返回 error 且一个都不删 —— 不能把"查不到"当成"都过期了"。
func (m *Manager) purgeIdleWorkspaceCaches(window time.Duration) (int, int64, error) {
	if window <= 0 {
		return 0, 0, nil
	}
	cacheCutoff := time.Now().Add(-window)
	repoCutoff := cacheCutoff

	// 查出所有未删除任务的「已结束意图」与「活跃意图」，用于准确保护正在跑的意图。
	// 必须按 tasks.exploration_id 反查真实 tasks.id，避免 exploration_id 与 task_id 错位。
	termRows, err := m.pg.Query(`
		SELECT task.id, node.id
		FROM exploration_nodes node
		JOIN tasks task ON task.exploration_id = node.exploration_id
		WHERE node.kind = 'intent'
		  AND task.deleted_at IS NULL
		  AND node.state IN ('done','blocked','exhausted','stopped')`)
	if err != nil {
		return 0, 0, err
	}
	terminal := map[int64]map[string]bool{}
	for termRows.Next() {
		var taskID, nodeID int64
		if err := termRows.Scan(&taskID, &nodeID); err != nil {
			continue
		}
		if terminal[taskID] == nil {
			terminal[taskID] = map[string]bool{}
		}
		terminal[taskID]["i"+strconv.FormatInt(nodeID, 10)] = true
	}
	termRows.Close()
	if err := termRows.Err(); err != nil {
		return 0, 0, err
	}

	actRows, err := m.pg.Query(`
		SELECT task.id, node.id
		FROM exploration_nodes node
		JOIN tasks task ON task.exploration_id = node.exploration_id
		WHERE node.kind = 'intent'
		  AND task.deleted_at IS NULL
		  AND node.state IN ('open','running')`)
	if err != nil {
		return 0, 0, err
	}
	active := map[int64]map[string]bool{}
	for actRows.Next() {
		var taskID, nodeID int64
		if err := actRows.Scan(&taskID, &nodeID); err != nil {
			continue
		}
		if active[taskID] == nil {
			active[taskID] = map[string]bool{}
		}
		active[taskID]["i"+strconv.FormatInt(nodeID, 10)] = true
	}
	actRows.Close()
	if err := actRows.Err(); err != nil {
		return 0, 0, err
	}

	liveRows, err := m.pg.Query(`SELECT id FROM tasks WHERE deleted_at IS NULL`)
	if err != nil {
		return 0, 0, err
	}
	liveTasks := map[int64]bool{}
	for liveRows.Next() {
		var id int64
		if err := liveRows.Scan(&id); err != nil {
			continue
		}
		liveTasks[id] = true
	}
	liveRows.Close()
	if err := liveRows.Err(); err != nil {
		return 0, 0, err
	}

	tasksRoot := filepath.Join(m.dir, "tasks")
	taskEntries, err := os.ReadDir(tasksRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}

	var (
		touched int
		freed   int64
	)
	for _, te := range taskEntries {
		if !te.IsDir() || !isAllDigits(te.Name()) {
			continue
		}
		taskID, _ := strconv.ParseInt(te.Name(), 10, 64)
		if !liveTasks[taskID] {
			continue
		}
		term := terminal[taskID]
		act := active[taskID]
		taskDir := filepath.Join(tasksRoot, te.Name())
		subEntries, err := os.ReadDir(taskDir)
		if err != nil {
			continue
		}
		for _, se := range subEntries {
			if !se.IsDir() {
				continue
			}
			subName := se.Name()
			if workspaceKeepDirs[subName] || subName == "output" || act[subName] {
				continue
			}
			// 标准数字意图目录（i<数字>）必须是已终态；
			// 非规范自建子目录（如 i45192_x8、igitfull、irelease）直接按静默期扫描其派生目录。
			if isCanonicalIntentDir(subName) && !term[subName] {
				continue
			}
			dir := filepath.Join(taskDir, subName)
			got, err := pruneWorkspaceDir(dir, cacheCutoff, repoCutoff)
			if err != nil {
				log.Printf("[workspace-retention] 处理 %s 失败: %v", dir, err)
				continue
			}
			if got > 0 {
				touched++
				freed += got
				log.Printf("[workspace-retention] 任务 #%d 目录 %s: 释放 %.1f MB",
					taskID, subName, float64(got)/1048576)
			}
		}
	}
	return touched, freed, nil
}

// ── 可回收清单 ────────────────────────────────────────────────────────────────
//
// 自动清理和「空间清理」页共用同一套判定：先把一个目录扫成「可回收清单」，
// 再由调用方决定是只统计（预览）还是真删。这样页面上看到的数字和实际会删的
// 东西必然一致 —— 两套判定分叉是最容易出事故的地方。

// 可回收类别。页面上按这几个维度分组，reclaim 接口也用它做筛选键。
const (
	reclaimSource   = "source"   // 整份源码副本 / git 对象
	reclaimArchive  = "archive"  // 下载来的压缩包
	reclaimCache    = "cache"    // node_modules / 镜像层 / 浏览器
	reclaimScratch  = "scratch"  // 解包、构建、干活目录
	reclaimCoreDump = "coredump" // 崩溃转储
)

// reclaimCategoryLabels 是给人看的名字。
var reclaimCategoryLabels = map[string]string{
	reclaimSource:   "源码副本",
	reclaimArchive:  "压缩包",
	reclaimCache:    "构建缓存",
	reclaimScratch:  "过程目录",
	reclaimCoreDump: "core dump",
}

// reclaimCategoryOrder 固定顺序，页面每次刷新不会跳位置。
var reclaimCategoryOrder = []string{
	reclaimSource, reclaimCache, reclaimScratch, reclaimArchive, reclaimCoreDump,
}

// workspaceReclaimItem 是「一次可回收动作」的最小单位。
type workspaceReclaimItem struct {
	Path     string `json:"path"`
	Category string `json:"category"`
	Bytes    int64  `json:"bytes"`
	File     bool   `json:"file"`
}

// workspaceScan 是一次目录扫描的结果：总量、最后写入时间、可回收清单。
type workspaceScan struct {
	Total     int64
	LastWrite time.Time
	Items     []workspaceReclaimItem
}

// BytesByCategory 把可回收清单汇总成 类别 → 字节。
func (s workspaceScan) BytesByCategory() map[string]int64 {
	out := make(map[string]int64, len(reclaimCategoryOrder))
	for _, it := range s.Items {
		out[it.Category] += it.Bytes
	}
	return out
}

// classifyWorkspaceDir 返回目录的可回收类别，以及它是否该走更长的静默期。
//
// slow 的判定沿用原来的口径：整份源码副本（repos/clones/mirrors）和干活目录
// work/ 重新拿回来的代价高，等 24 小时；git 对象、node_modules、解包目录这类
// 一条命令就能重建，6 小时就够。
func classifyWorkspaceDir(name string, isGitPack bool) (category string, slow bool) {
	switch {
	case isGitPack, strings.HasSuffix(name, ".git"):
		return reclaimSource, false
	case workspaceRepoNames[name]:
		return reclaimSource, true
	case workspaceCacheNames[name], strings.HasSuffix(name, "_layers"):
		return reclaimCache, false
	case workspaceWorkNames[name]:
		return reclaimScratch, true
	case workspaceScratchNames[name]:
		return reclaimScratch, false
	}
	return "", false
}

// dirIdleAndSize 一次遍历同时回答三件事：这棵子树在 cutoff 之后有没有写过、
// 一共多少字节、最后写入时间。
//
// 拆成 dirIdleSince + pathSize 两次 walk 会把 IO 翻倍，而这三件事看的是同一批
// stat。自动清理每 10 分钟跑一轮，这个差别在 24 GB 的盘上很实在。
func dirIdleAndSize(root string, cutoff time.Time) (idle bool, size int64, last time.Time) {
	idle = true
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		size += info.Size()
		if info.ModTime().After(last) {
			last = info.ModTime()
		}
		if info.ModTime().After(cutoff) {
			idle = false
		}
		return nil
	})
	return idle, size, last
}

// scanWorkspaceDir 把一个目录扫成可回收清单。只读，不删任何东西。
//
// 判定与 pruneWorkspaceDir 历史行为逐条对齐：
//   - artifacts / releases 整棵跳过（证据）；
//   - 类别目录命中即整片计入，并跳过其子树（外层已整片算过）；
//   - 类别目录要过静默期才算可回收，未过的不进清单（不是「以后再说」，是压根不列）；
//   - 压缩包和 core dump 按文件自身的 mtime 判。
func scanWorkspaceDir(root string, cacheCutoff, repoCutoff time.Time) workspaceScan {
	var scan workspaceScan
	if root == "" {
		return scan
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 单个条目读不到就跳过，不中断整轮
		}
		if !d.IsDir() {
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			scan.Total += info.Size()
			if info.ModTime().After(scan.LastWrite) {
				scan.LastWrite = info.ModTime()
			}
			if pathHasDir(root, p, workspaceKeepDirs) {
				return nil
			}
			if info.ModTime().After(cacheCutoff) {
				return nil
			}
			switch {
			case isWorkspaceArchive(d.Name()):
				scan.Items = append(scan.Items, workspaceReclaimItem{
					Path: p, Category: reclaimArchive, Bytes: info.Size(), File: true,
				})
			case isCoreDump(d.Name(), info):
				scan.Items = append(scan.Items, workspaceReclaimItem{
					Path: p, Category: reclaimCoreDump, Bytes: info.Size(), File: true,
				})
			}
			return nil
		}
		if p == root {
			return nil
		}
		// 证据目录整棵保留：artifacts/rootfs 这种同名目录也不能删。
		if pathHasDir(root, p, workspaceKeepDirs) {
			return fs.SkipDir
		}
		name := d.Name()
		base := filepath.Base(p)
		// git 打包对象：任意父目录名下都算（repos/vllm.git/objects/pack 这类）
		isGitPack := base == "pack" && filepath.Base(filepath.Dir(p)) == "objects"

		category, slow := classifyWorkspaceDir(name, isGitPack)
		if category == "" {
			return nil
		}
		cutoff := cacheCutoff
		if slow {
			cutoff = repoCutoff
		}
		idle, size, last := dirIdleAndSize(p, cutoff)
		scan.Total += size
		if last.After(scan.LastWrite) {
			scan.LastWrite = last
		}
		if idle {
			if category == reclaimScratch && dirContainsDataFiles(p) {
				// 目录里有下载的表格 / JSON 等目标数据：不能整片删，
				// 只回收数据文件之外的缓存内容。
				scan.Items = append(scan.Items, scanScratchPreservingData(p, category, cutoff)...)
			} else {
				scan.Items = append(scan.Items, workspaceReclaimItem{
					Path: p, Category: category, Bytes: size,
				})
			}
		} else if isWorkspaceContainerDir(name) {
			// 集合型目录（work/、repos/、clones/、downloads/）里正在写第 N 个子项时，
			// 其余已过静默期的独立子目录/文件照常按子项粒度回收，避免整棵树永远清不掉。
			if children, readErr := os.ReadDir(p); readErr == nil {
				for _, child := range children {
					cname := child.Name()
					if workspaceKeepDirs[cname] {
						continue
					}
					cp := filepath.Join(p, cname)
					if child.IsDir() {
						cIdle, cSize, _ := dirIdleAndSize(cp, cutoff)
						if !cIdle {
							continue
						}
						if cSize == 0 {
							cInfo, ierr := child.Info()
							if ierr != nil || cInfo.ModTime().After(cutoff) {
								continue
							}
						}
						if category == reclaimScratch && !isRebuildableDirName(cname) && !isSourceCopyDir(cp) && dirContainsDataFiles(cp) {
							scan.Items = append(scan.Items, scanScratchPreservingData(cp, category, cutoff)...)
							continue
						}
						scan.Items = append(scan.Items, workspaceReclaimItem{
							Path: cp, Category: category, Bytes: cSize,
						})
					} else {
						if isWorkspaceDataFile(cname) {
							continue // 目标数据：不管在不在集合目录里都保留
						}
						cInfo, ierr := child.Info()
						if ierr != nil || !cInfo.Mode().IsRegular() || cInfo.ModTime().After(cutoff) {
							continue
						}
						cCat := category
						if isWorkspaceArchive(cname) {
							cCat = reclaimArchive
						} else if isCoreDump(cname, cInfo) {
							cCat = reclaimCoreDump
						}
						scan.Items = append(scan.Items, workspaceReclaimItem{
							Path: cp, Category: cCat, Bytes: cInfo.Size(), File: true,
						})
					}
				}
			}
		}
		return fs.SkipDir
	})
	return scan
}

// applyWorkspaceReclaim 执行一份可回收清单，返回释放的字节数。
func applyWorkspaceReclaim(items []workspaceReclaimItem) (int64, error) {
	var freed int64
	for _, it := range items {
		if it.File {
			info, err := os.Lstat(it.Path)
			if err != nil || info.IsDir() {
				continue // 扫描到删除之间已被任务自己删掉
			}
			if err := os.Remove(it.Path); err != nil {
				log.Printf("[workspace-retention] 删 %s 失败: %v", it.Path, err)
				continue
			}
			freed += it.Bytes
			continue
		}
		if _, err := os.Stat(it.Path); err != nil {
			continue
		}
		if err := os.RemoveAll(it.Path); err != nil {
			log.Printf("[workspace-retention] 删 %s 失败: %v", it.Path, err)
			continue
		}
		freed += it.Bytes
	}
	return freed, nil
}

// pruneWorkspaceDir 删一个意图目录下可再获取的缓存，返回释放的字节数。
//
// 迭代目录本身保留。cmd-output / screenshots 等产出目录不在白名单里，
// 不会被碰到；artifacts / releases 整棵跳过。
func pruneWorkspaceDir(root string, cacheCutoff, repoCutoff time.Time) (int64, error) {
	return applyWorkspaceReclaim(scanWorkspaceDir(root, cacheCutoff, repoCutoff).Items)
}

// orphanTaskDirs 找出 tasks/ 下「库里已经没有对应任务」的目录。
//
// 上面那条清理路径是 DB 驱动的：先查终态意图，再定位 tasks/<task.id>/i<intent.id>。
// 任务行一旦没了（删任务时文件没删干净、库从备份恢复过、软删除行被硬删），
// 这些目录就再也不会被任何人认领，成了盘上的死重量。这一条补的就是那个缺口。
//
// live 是库里 deleted_at IS NULL 的任务 ID 集合。只返回数字命名、且过了静默期
// 的目录；非数字条目一律不碰 —— 宁可漏，也不误删一个还没登记进来的新任务。
func orphanTaskDirs(tasksDir string, live map[string]bool, cutoff time.Time, running func(string) bool) []string {
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isAllDigits(name) || live[name] {
			continue
		}
		// 内存里正在跑的任务一定还在库里；这里只是防御 —— 万一查询赶上
		// 一次读不到的中间态，也不能把正在干活的工作区删了。
		if running != nil && running(name) {
			continue
		}
		p := filepath.Join(tasksDir, name)
		if !dirIdleSince(p, cutoff) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// stageForDelete 把目录原子改名到 .delete-staging 下，返回隔离后的路径。
//
// 先改名再删的理由和删任务时一样：RemoveAll 一个 4 GB 的目录要几十秒，
// 中途崩了会留下半棵树。改名是同一文件系统内的瞬时操作，之后就算失败，
// 残留也集中在一个明确标记的地方，不会被当成活任务目录。
func stageForDelete(dataDir, dir string) (string, error) {
	parent := filepath.Join(dataDir, ".delete-staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	staged, err := os.MkdirTemp(parent, "orphan-")
	if err != nil {
		return "", err
	}
	// MkdirTemp 建出来的目录占了名字，rename 的目标必须不存在，先摘掉。
	if err := os.Remove(staged); err != nil {
		return "", err
	}
	if err := os.Rename(dir, staged); err != nil {
		return "", err
	}
	return staged, nil
}

// purgeOrphanTaskDirs 删掉库里已经没有任务的整片工作区。
func (m *Manager) purgeOrphanTaskDirs(window time.Duration) (int, int64, error) {
	if window <= 0 || m == nil || m.pg == nil || m.dir == "" {
		return 0, 0, nil
	}
	rows, err := m.pg.Query(`SELECT id FROM tasks WHERE deleted_at IS NULL`)
	if err != nil {
		return 0, 0, err
	}
	live := make(map[string]bool, 256)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			continue
		}
		live[strconv.FormatInt(id, 10)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		// 查不全就一个都不删：把「读失败」当成「都过期了」是这套清理最忌讳的事。
		return 0, 0, err
	}

	cutoff := time.Now().Add(-window)
	dirs := orphanTaskDirs(filepath.Join(m.dir, "tasks"), live, cutoff, func(id string) bool {
		_, ok := m.Task(id)
		return ok
	})
	var (
		n     int
		freed int64
	)
	for _, dir := range dirs {
		sz := pathSize(dir)
		staged, err := stageForDelete(m.dir, dir)
		if err != nil {
			log.Printf("[workspace-retention] 隔离孤儿任务目录 %s 失败: %v", dir, err)
			continue
		}
		if err := os.RemoveAll(staged); err != nil {
			log.Printf("[workspace-retention] 删孤儿任务目录 %s 失败: %v", dir, err)
			continue
		}
		n++
		freed += sz
		log.Printf("[workspace-retention] 孤儿任务目录 %s: 释放 %.1f MB", dir, float64(sz)/1048576)
	}
	return n, freed, nil
}

// dirIdleSince 判断目录里的**文件**在 cutoff 之后有没有被写过。
//
// 只看普通文件的 mtime，不看目录的：目录的 mtime 在子项增删时就会刷新，
// 包括我们自己删缓存时把父目录刷新一遍 —— 那会让一个再也没有内容的目录
// 永远显得“刚刚有活动”，清理就永远推进不下去。
//
// 用 WalkDir + 提前返回：活跃目录通常扫几个条目就命中，成本很低；
// 真正安静的目录才会走完全程，而那正是我们要删的。
func dirIdleSince(root string, cutoff time.Time) bool {
	idle := true
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.ModTime().After(cutoff) {
			idle = false
			return fs.SkipAll
		}
		return nil
	})
	return idle
}

// pathSize 统计目录下所有普通文件的总字节数，用来在日志里报「释放了多少」。
// 读不到的条目直接跳过 —— 这里只是统计，不该因为一个坏链接中断清理。
func pathSize(p string) int64 {
	var total int64
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
