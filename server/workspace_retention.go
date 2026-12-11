package server

import (
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
//  2. 只删白名单目录，且只在它们能重新获取时：
//     git 打包对象、裸仓库、源码副本、node_modules、镜像层、playwright 浏览器。
//     cmd-output / screenshots / 报告 / 脚本 / 抓到的响应体一概不碰。
//  3. 目录里在保留窗口内还有写入就整体跳过（可能 agent 又回来用了）。
//  4. 保留小时数 = 0（默认值）时整个功能关闭。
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

	// 默认 3GB，与宿主机 gc-redownloadable.sh 的触发线一致。
	defaultWorkspaceMinFreeMB = 3000

	// settingWorkspaceExtraCaches 是 dataDir 之外的缓存目录（逗号分隔）。
	// XDG_CACHE_HOME 下的 pip/npm 会自动带上，这里用于部署专属路径。
	settingWorkspaceExtraCaches = "tasks.extra_cache_dirs"

	// emergencyWindow 是紧急模式下的保留窗口：磁盘快满时，把「6 小时没动过」
	// 放宽成「10 分钟没动过」，先把盘救回来。只作用于缓存类目标，源码副本
	// 仍然等满 workspaceRepoMinHours。
	emergencyWindow = 10 * time.Minute

	// 每 10 分钟扫一次。候选集已由 completed_at 在 SQL 里筛过，
	// 每轮实际只 walk 少数过期目录，频率高才能在磁盘被吃满之前跟上增长。
	workspaceRetentionInterval = 10 * time.Minute

	// 整份源码副本（clones/mirrors/repos）比 git 对象更贵 —— 重新克隆要时间，
	// 而且可能已经 clone 不到了。至少留够 24 小时才动。
	workspaceRepoMinHours = 24
)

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
var workspaceArchiveSuffixes = []string{".tar.gz", ".tar.xz", ".tar.bz2", ".tgz", ".tbz2", ".zip"}

// workspaceKeepDirs 下的压缩包可能是目标证据（下载到的样本、发布包），
// 与宿主脚本的 artifacts/releases 例外保持一致，一律保留。
var workspaceKeepDirs = map[string]bool{"artifacts": true, "releases": true}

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

// workspaceCacheHours 读保留窗口。读不到 / 非法 / 负数一律回落默认值。
func (m *Manager) workspaceCacheHours() int {
	if m == nil || m.pg == nil {
		return defaultWorkspaceCacheHours
	}
	v, ok, err := m.pg.GetSetting(settingWorkspaceCacheHours)
	if err != nil || !ok {
		return defaultWorkspaceCacheHours
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultWorkspaceCacheHours
	}
	return n
}

// SetWorkspaceCacheHours 写保留窗口（0 = 关闭）。给设置页/命令行用。
func (m *Manager) SetWorkspaceCacheHours(hours int) error {
	if hours < 0 {
		hours = 0
	}
	return m.pg.SetSetting(settingWorkspaceCacheHours, strconv.Itoa(hours))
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

// retentionWindow 返回这一轮实际使用的保留窗口。
//
// 磁盘充裕 → 正常窗口（hours）。
// 可用空间低于 minFreeMB → 紧急窗口：把「6 小时没动过」放宽成「10 分钟没动过」。
// 读不到剩余空间（freeBytes<=0）时保守地按正常窗口走，不因为一次读取失败就
// 突然改成激进清理。
func retentionWindow(hours int, freeBytes int64, minFreeMB int) time.Duration {
	if hours <= 0 {
		return 0
	}
	normal := time.Duration(hours) * time.Hour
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
		out = append(out, filepath.Join(base, "pip"), filepath.Join(base, "npm"))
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

// startWorkspaceRetention 启动即清一次，之后每 30 分钟一次。
func (m *Manager) startWorkspaceRetention() {
	if m == nil || m.dir == "" {
		return
	}
	clean := func() {
		hours := m.workspaceCacheHours()
		if hours <= 0 {
			return
		}
		// 磁盘紧张时把窗口缩短到 emergencyWindow。读不到剩余空间时
		// retentionWindow 会保守地返回正常窗口，不会因为一次 statfs 失败
		// 就突然改成激进清理。
		free, _ := diskFreeBytes(m.dir)
		window := retentionWindow(hours, free, m.workspaceMinFreeMB())
		if window <= 0 {
			return
		}
		if window < time.Duration(hours)*time.Hour {
			log.Printf("[workspace-retention] 可用空间仅 %.0f MB，进入紧急模式（窗口 %v）",
				float64(free)/1048576, window)
		}
		n, freed, err := m.purgeIdleWorkspaceCaches(window)
		if err != nil {
			log.Printf("[workspace-retention] 清理失败: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个已结束意图的缓存，释放 %.1f MB（窗口 %v）",
				n, float64(freed)/1048576, window)
		}
		// dataDir 之外的包管理器缓存（pip/npm/部署自带），同一个窗口。
		if cn, cfreed := m.purgeExtraCacheDirs(window); cn > 0 {
			log.Printf("[workspace-retention] 已清理 %d 个外部缓存目录，释放 %.1f MB",
				cn, float64(cfreed)/1048576)
		}
	}
	clean()
	go func() {
		t := time.NewTicker(workspaceRetentionInterval)
		defer t.Stop()
		for range t.C {
			clean()
		}
	}()
}

// workspaceIntent 是一个已结束意图的定位信息。
type workspaceIntent struct {
	taskID   int64
	intentID int64
}

// purgeIdleWorkspaceCaches 清理已结束意图目录里可再获取的缓存。
//
// window 是本轮使用的保留窗口：正常模式下由 tasks.cache_retention_hours
// 决定，磁盘告急时由 retentionWindow 缩短到 emergencyWindow。
//
// 返回 (清理了几个意图目录, 释放字节数, error)。
// 数据库查询失败时返回 error 且一个都不删 —— 不能把"查不到"当成"都过期了"。
func (m *Manager) purgeIdleWorkspaceCaches(window time.Duration) (int, int64, error) {
	if window <= 0 {
		return 0, 0, nil
	}
	cacheCutoff := time.Now().Add(-window)
	// 源码副本即便在紧急模式下也等满 24 小时：它们重新克隆可能要几十分钟，
	// 而且有些目标可能已经 clone 不到了。
	repoWindow := window
	if repoWindow < workspaceRepoMinHours*time.Hour {
		repoWindow = workspaceRepoMinHours * time.Hour
	}
	repoCutoff := time.Now().Add(-repoWindow)

	// 终态意图：这些意图的 worker 已经退场，工作区不会再有新增产出。
	// 注意 kind 用的是数据库里的实际取值，见 db/exploration.go。
	//
	// 先用时间在 SQL 里筛一道：只取「结束得足够久」的意图。这比把几千个
	// 目录全 walk 一遍便宜得多，也能避免刚跑完还在收尾的目录被盯上。
	// completed_at 可能为空（老数据），回落 updated_at。
	//
	// 这里的 join 不能省：工作目录是 data/tasks/<task.id>/i<intent.id>，路径里
	// 用的是 **tasks.id**，而 exploration_nodes 里只有 exploration_id。
	// explorations 和 tasks 是两个独立序列，两者的 id 只在「从空库按顺序建」
	// 时碰巧同值，删过任务或建过派生任务之后就会错开 —— 直接拿 exploration_id
	// 当目录名，轻则一个目录都匹配不到（清理器静默不干活），重则删掉另一个
	// 任务的工作区。所以必须按 tasks.exploration_id 反查真实 task id。
	rows, err := m.pg.Query(`
		SELECT task.id, node.id
		FROM exploration_nodes node
		JOIN tasks task ON task.exploration_id = node.exploration_id
		WHERE node.kind = 'intent'
		  AND task.deleted_at IS NULL
		  AND node.state IN ('done','blocked','exhausted','stopped')
		  AND COALESCE(node.completed_at, node.updated_at) < $1`, cacheCutoff)
	if err != nil {
		return 0, 0, err
	}
	var todo []workspaceIntent
	for rows.Next() {
		var it workspaceIntent
		if err := rows.Scan(&it.taskID, &it.intentID); err != nil {
			continue
		}
		todo = append(todo, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	var (
		touched int
		freed   int64
	)
	for _, it := range todo {
		dir := filepath.Join(m.dir, "tasks",
			strconv.FormatInt(it.taskID, 10),
			"i"+strconv.FormatInt(it.intentID, 10))
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		got, err := pruneWorkspaceDir(dir, cacheCutoff, repoCutoff)
		if err != nil {
			log.Printf("[workspace-retention] 处理 %s 失败: %v", dir, err)
			continue
		}
		if got > 0 {
			touched++
			freed += got
			log.Printf("[workspace-retention] 任务 #%d 意图 #%d: 释放 %.1f MB",
				it.taskID, it.intentID, float64(got)/1048576)
		}
	}
	return touched, freed, nil
}

// pruneWorkspaceDir 删一个意图目录下可再获取的缓存，返回释放的字节数。
//
// 迭代目录本身保留。cmd-output / screenshots 等产出目录不在白名单里，
// 不会被碰到。
func pruneWorkspaceDir(root string, cacheCutoff, repoCutoff time.Time) (int64, error) {
	var (
		freed    int64
		delDirs  []string
		delFiles []string
	)

	// 先收集要删的目标。用 WalkDir 而不是递归 RemoveAll，
	// 是为了在删父目录时不再走进去（外层已整片消失）。
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 单个条目读不到就跳过，不中断整轮
		}
		if !d.IsDir() {
			// 压缩包：artifacts/ releases/ 下的是证据，保留。
			if isWorkspaceArchive(d.Name()) && !pathHasDir(root, p, workspaceKeepDirs) {
				delFiles = append(delFiles, p)
			}
			return nil
		}
		if p == root {
			return nil
		}
		name := d.Name()
		base := filepath.Base(p)

		// git 打包对象：任意父目录名下都算（repos/vllm.git/objects/pack 这类）
		isGitPack := base == "pack" && filepath.Base(filepath.Dir(p)) == "objects"

		switch {
		case isGitPack:
			delDirs = append(delDirs, p)
			return fs.SkipDir
		case strings.HasSuffix(name, ".git"):
			// 裸仓库整目录
			delDirs = append(delDirs, p)
			return fs.SkipDir
		case workspaceCacheNames[name] || strings.HasSuffix(name, "_layers"):
			delDirs = append(delDirs, p)
			return fs.SkipDir
		case workspaceRepoNames[name]:
			// 源码副本：需要过更长的静默期
			if !dirIdleSince(p, repoCutoff) {
				return fs.SkipDir
			}
			delDirs = append(delDirs, p)
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	for _, p := range delDirs {
		// 目录在本次扫描前可能已被任务自己删掉
		if _, err := os.Stat(p); err != nil {
			continue
		}
		// 缓存类目标也要过静默期：刚写完还在用的不能动
		if !dirIdleSince(p, cacheCutoff) {
			continue
		}
		sz := pathSize(p)
		if err := os.RemoveAll(p); err != nil {
			log.Printf("[workspace-retention] 删 %s 失败: %v", p, err)
			continue
		}
		freed += sz
	}

	for _, p := range delFiles {
		info, err := os.Lstat(p)
		if err != nil || info.IsDir() {
			continue
		}
		// 文件没有「子项」可判活跃，直接看自己的 mtime。
		if info.ModTime().After(cacheCutoff) {
			continue
		}
		sz := info.Size()
		if err := os.Remove(p); err != nil {
			log.Printf("[workspace-retention] 删 %s 失败: %v", p, err)
			continue
		}
		freed += sz
	}
	return freed, nil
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
