package server

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// 这一组测试只碰 pruneWorkspaceDir / dirIdleSince 这两个纯文件系统函数，
// 不连数据库 —— 清理器的「哪些意图该清」由 SQL 决定，而「清什么」全在这里。
// 两件事分开测，删除边界才能被说明白。

// mkFiles 在目录下造出若干文件，并把 mtime 统一设成 age 之前。
func mkFiles(t *testing.T, root string, age time.Duration, rels ...string) {
	t.Helper()
	now := time.Now().Add(-age)
	for _, rel := range rels {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now, now); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// TestPruneWorkspaceDirRemovesCachesKeepsOutput 是这套清理的核心承诺：
// 缓存目录整片消失，产出目录一个字节不动。
func TestPruneWorkspaceDirRemovesCachesKeepsOutput(t *testing.T) {
	root := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, root, old,
		"node_modules/left-pad/index.js",       // 缓存：npm install 可重建
		"repo/.git/objects/pack/pack-abc.pack", // git 打包对象：fetch 可重建
		"build/blobs/sha256/deadbeef",          // 镜像层：docker pull 可重建
		"playwright-browsers/chromium/chrome",  // 浏览器：npx playwright install
		"cmd-output/scan.xml",                  // 产出：绝不能碰
		"screenshots/login.png",                // 产出：绝不能碰
		"report.md",                            // 产出：绝不能碰
		"exploit.py",                           // 产出：绝不能碰
		"output/blobs-are-not-layers-here.txt", // 名字不含白名单 → 保留
	)

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)
	freed, err := pruneWorkspaceDir(root, cacheCutoff, repoCutoff)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if freed <= 0 {
		t.Fatalf("报告释放 0 字节，说明一个都没删")
	}

	gone := []string{
		"node_modules",
		"repo/.git/objects/pack",
		"build/blobs",
		"playwright-browsers",
	}
	for _, rel := range gone {
		if exists(filepath.Join(root, rel)) {
			t.Errorf("缓存目录应被删除，却还在: %s", rel)
		}
	}
	kept := []string{
		"cmd-output/scan.xml",
		"screenshots/login.png",
		"report.md",
		"exploit.py",
		"output/blobs-are-not-layers-here.txt",
	}
	for _, rel := range kept {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("产出文件被误删: %s", rel)
		}
	}
	// 意图目录本身必须留着 —— agent 引用过的路径依然要有效。
	if !exists(root) {
		t.Fatal("意图工作目录本身被删了")
	}
}

// TestPruneWorkspaceDirRespectsIdleWindow 验证「窗口内还有写入就跳过」。
// 这是防止清掉正在使用的目录的唯一一道闸。
func TestPruneWorkspaceDirRespectsIdleWindow(t *testing.T) {
	root := t.TempDir()
	// 两个独立的缓存目录：一个刚写过，一个安静很久。
	// 必须是并列目录而不是同一个 node_modules 的子目录 —— 删除粒度是
	// 「整个命中白名单的目录」，见下一个测试。
	mkFiles(t, root, 0, "node_modules/index.js")
	mkFiles(t, root, 48*time.Hour, "playwright-browsers/chromium/chrome")

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, repoCutoff); err != nil {
		t.Fatalf("prune: %v", err)
	}

	if !exists(filepath.Join(root, "node_modules/index.js")) {
		t.Error("刚写入过的缓存被删了 —— 静默期没生效")
	}
	if exists(filepath.Join(root, "playwright-browsers")) {
		t.Error("安静 48h 的缓存没被删")
	}
}

// TestPruneWorkspaceDirRemovesArchives 覆盖宿主脚本里一直有、Go 侧原先漏掉的一类：
// 下载下来的压缩包。artifacts/ releases/ 下的可能是目标证据，必须保留；
// 窗口内刚下载的也要留着（agent 可能还没解开）。
func TestPruneWorkspaceDirRemovesArchives(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, 48*time.Hour,
		"downloads/scan.tar.gz",
		"downloads/bundle.zip",
		"downloads/dump.TGZ",      // 大小写不敏感
		"artifacts/sample.zip",    // 例外：样本
		"releases/app-1.0.tar.gz", // 例外：发布包
		"cmd-output/raw.txt",      // 产出
	)
	mkFiles(t, root, 0, "downloads/fresh.zip") // 窗口内刚下载

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}

	gone := []string{
		"downloads/scan.tar.gz",
		"downloads/bundle.zip",
		"downloads/dump.TGZ",
	}
	for _, rel := range gone {
		if exists(filepath.Join(root, rel)) {
			t.Errorf("过期压缩包应被删除，却还在: %s", rel)
		}
	}
	kept := []string{
		"artifacts/sample.zip",
		"releases/app-1.0.tar.gz",
		"cmd-output/raw.txt",
		"downloads/fresh.zip",
	}
	for _, rel := range kept {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("不该删的文件被删了: %s", rel)
		}
	}
}

// TestPruneWorkspaceDirKeepsDataFiles 钉住「下载的表格 / JSON 等目标数据不清理」：
// downloads/ 里的 csv、json 必须留下，压缩包照删；work/ 里的数据文件也要留住，
// 其余可重建内容照常回收。
func TestPruneWorkspaceDirKeepsDataFiles(t *testing.T) {
	root := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, root, old,
		"downloads/users.csv",
		"downloads/export.json",
		"downloads/old-pkg.zip",
		"work/report.json",
		"work/poc.py",
		"downloads/node_modules/pkg/package.json",
	)

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, kept := range []string{
		"downloads/users.csv",
		"downloads/export.json",
		"work/report.json",
	} {
		if !exists(filepath.Join(root, kept)) {
			t.Errorf("目标数据文件被误删: %s", kept)
		}
	}
	for _, gone := range []string{
		"downloads/old-pkg.zip",
		"work/poc.py",
		"downloads/node_modules",
	} {
		if exists(filepath.Join(root, gone)) {
			t.Errorf("应被回收的内容还在: %s", gone)
		}
	}
}

// TestPruneWorkspaceDirDataInDownloadsWithSibling 集合目录里部分子项活跃时，
// 已静默的含数据子目录也要逐项回收：数据留下，其他清掉。
func TestPruneWorkspaceDirDataInDownloadsWithSibling(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, 2*time.Hour,
		"downloads/dump/users.csv",
		"downloads/dump/tool.zip",
	)
	mkFiles(t, root, 0, "downloads/fresh/data.json")

	cutoff := time.Now().Add(-30 * time.Minute)
	sc := scanWorkspaceDir(root, cutoff, cutoff)
	applyWorkspaceReclaim(sc.Items)

	for _, kept := range []string{"downloads/dump/users.csv", "downloads/fresh/data.json"} {
		if !exists(filepath.Join(root, kept)) {
			t.Errorf("目标数据文件被误删: %s", kept)
		}
	}
	if exists(filepath.Join(root, "downloads/dump/tool.zip")) {
		t.Error("过期压缩包没被回收")
	}
}


// 低于阈值缩短到 emergencyWindow，阈值设 0 或读不到剩余空间时不动。
func TestRetentionWindow(t *testing.T) {
	cases := []struct {
		name    string
		hours   float64
		free    int64
		minFree int
		want    time.Duration
	}{
		{"关闭", 0, 10 << 30, 3000, 0},
		{"磁盘充裕", 6, 10 << 30, 3000, 6 * time.Hour},
		{"小数窗口 0.5 小时", 0.5, 10 << 30, 3000, 30 * time.Minute},
		{"低于阈值进紧急模式", 6, 1 << 30, 3000, emergencyWindow},
		{"小数窗口高于紧急窗口仍进紧急模式", 0.5, 1 << 30, 3000, emergencyWindow},
		{"小数窗口已短于紧急窗口保持原值", 0.1, 1 << 30, 3000, 6 * time.Minute},
		{"阈值设 0 = 关闭紧急模式", 6, 1 << 20, 0, 6 * time.Hour},
		{"读不到剩余空间按正常窗口", 6, 0, 3000, 6 * time.Hour},
		{"自定义窗口", 2, 10 << 30, 3000, 2 * time.Hour},
	}
	for _, c := range cases {
		if got := retentionWindow(c.hours, c.free, c.minFree); got != c.want {
			t.Errorf("%s: retentionWindow(%g, %d, %d)=%v，期望 %v",
				c.name, c.hours, c.free, c.minFree, got, c.want)
		}
	}
}

// TestSafeExtraCacheDir 盯的是「设置写错就删到整片目录」这个风险。
func TestSafeExtraCacheDir(t *testing.T) {
	okPaths := []string{
		"/root/.cache/pip",
		"/state/cache/npm",
		"/var/cache/apt",
	}
	for _, p := range okPaths {
		if !safeExtraCacheDir(p) {
			t.Errorf("应放行: %s", p)
		}
	}
	// 这些必须拒绝：根、空、单层目录、trailing slash 的根、浏览器目录。
	badPaths := []string{
		"", "   ", "/", "//", "/root", "/tmp", "/state",
		"/root/.cache/ms-playwright",
	}
	for _, p := range badPaths {
		if safeExtraCacheDir(p) {
			t.Errorf("应拒绝: %q", p)
		}
	}
}

// TestPurgeExtraCacheDirs 验证 dataDir 之外的缓存：过期清、刚写的留、
// 浏览器目录绝不动。
func TestPurgeExtraCacheDirs(t *testing.T) {
	root := t.TempDir()
	cacheHome := filepath.Join(root, "cache")
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	mkFiles(t, cacheHome, 48*time.Hour,
		"pip/http/body.bin",
		"ms-playwright/chromium-1255/chrome", // 浏览器：必须留
	)
	mkFiles(t, cacheHome, 0, "npm/_cacache/index") // 窗口内刚写过

	m := &Manager{dir: root}
	n, freed := m.purgeExtraCacheDirs(6 * time.Hour)
	if n != 1 {
		t.Fatalf("应清 1 个缓存目录（pip），实际 %d", n)
	}
	if freed <= 0 {
		t.Fatal("报告释放 0 字节")
	}
	if exists(filepath.Join(cacheHome, "pip")) {
		t.Error("过期的 pip 缓存没被清")
	}
	if !exists(filepath.Join(cacheHome, "npm/_cacache/index")) {
		t.Error("窗口内的 npm 缓存被误删")
	}
	if !exists(filepath.Join(cacheHome, "ms-playwright/chromium-1255/chrome")) {
		t.Error("浏览器目录被误删 —— broker 可能正在用")
	}
}

// TestPruneWorkspaceDirIsAllOrNothing 固定删除粒度：命中白名单的目录是**整体**
// 判定、整体删除的。一个 node_modules 里只要还有窗口内的写入，整棵目录都保留 ——
// 删掉一半模块树等于把工作区弄成坏的，而坏的工作区比占空间的工作区更贵。
func TestPruneWorkspaceDirIsAllOrNothing(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, 48*time.Hour, "node_modules/stale-pkg/index.js")
	mkFiles(t, root, 0, "node_modules/fresh-pkg/index.js") // 窗口内写入

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !exists(filepath.Join(root, "node_modules/stale-pkg/index.js")) {
		t.Error("同一 node_modules 下的旧包被单独删了 —— 粒度应是整目录")
	}
	if !exists(filepath.Join(root, "node_modules/fresh-pkg/index.js")) {
		t.Error("窗口内的包被删了")
	}
}

// TestPruneWorkspaceDirRepoNeedsLongerWindow 验证源码副本比缓存贵：
// 6 小时窗口下不动，24 小时窗口下才动。重新克隆可能已经拿不到了。
func TestPruneWorkspaceDirRepoNeedsLongerWindow(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, 10*time.Hour, "clones/target/src/main.go")
	mkFiles(t, root, 48*time.Hour, "mirrors/old/src/main.go")

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, repoCutoff); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !exists(filepath.Join(root, "clones/target")) {
		t.Error("10 小时的源码副本被 6 小时窗口清掉了 —— 应等满 24h")
	}
	if exists(filepath.Join(root, "mirrors/old")) {
		t.Error("48 小时的源码副本没被清")
	}
}

// TestDirIdleSinceIgnoresDirMtime 回归一个会让清理永远推进不下去的坑：
// 只看普通文件的 mtime。目录 mtime 在子项增删时刷新（包括我们自己删缓存时
// 刷新的父目录），若把目录 mtime 算进去，删掉内容后的目录会永远显得「刚活动过」。
func TestDirIdleSinceIgnoresDirMtime(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, 48*time.Hour, "inner/old.txt")
	// 把目录本身摸新
	now := time.Now()
	if err := os.Chtimes(filepath.Join(root, "inner"), now, now); err != nil {
		t.Fatal(err)
	}
	if !dirIdleSince(root, now.Add(-6*time.Hour)) {
		t.Error("目录 mtime 被算进了静默判断")
	}
	// 但目录里有新文件时必须判为活跃
	mkFiles(t, root, 0, "inner/new.txt")
	if dirIdleSince(root, now.Add(-6*time.Hour)) {
		t.Error("目录里有新写入却判为安静")
	}
}

// TestWorkspaceCacheHoursClamp 验证设置读取的容错：非法值一律回落默认，
// 负数夹到 0（关闭），不能出现「负窗口 = 永远清理」。
func TestWorkspaceCacheHoursClamp(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("需要 PostgreSQL: %v", err)
	}
	defer m.pg.Close()

	// 这个测试会往共享库里写设置项，跑之前先抹掉自己可能留下的残行。
	// 否则同一条用例第二次跑时，「未设置」那个断言看到的是上一轮写的 12，
	// 变成顺序依赖 —— 单跑绿、全量红，是最难查的那种假失败。
	if _, err := m.pg.Exec(`DELETE FROM settings WHERE key = $1`, settingWorkspaceCacheHours); err != nil {
		t.Fatal(err)
	}
	// defer 是 LIFO：这一条会在上面的 Close 之前跑，所以还能用连接。
	defer func() {
		_, _ = m.pg.Exec(`DELETE FROM settings WHERE key = $1`, settingWorkspaceCacheHours)
	}()

	if got := m.workspaceCacheHours(); got != defaultWorkspaceCacheHours {
		t.Errorf("未设置时应回落到默认 %d，实际 %g", defaultWorkspaceCacheHours, got)
	}
	for _, bad := range []string{"abc", "", "-5", "  "} {
		if err := m.pg.SetSetting(settingWorkspaceCacheHours, bad); err != nil {
			t.Fatal(err)
		}
		if got := m.workspaceCacheHours(); got != defaultWorkspaceCacheHours {
			t.Errorf("非法值 %q 应回落默认 %d，实际 %g", bad, defaultWorkspaceCacheHours, got)
		}
	}
	if err := m.SetWorkspaceCacheHours(-3); err != nil {
		t.Fatal(err)
	}
	if got := m.workspaceCacheHours(); got != 0 {
		t.Errorf("负数应夹到 0（关闭），实际 %g", got)
	}
	if err := m.SetWorkspaceCacheHours(0.5); err != nil {
		t.Fatal(err)
	}
	if got := m.workspaceCacheHours(); got != 0.5 {
		t.Errorf("应读到 0.5，实际 %g", got)
	}
	if err := m.SetWorkspaceCacheHours(12); err != nil {
		t.Fatal(err)
	}
	if got := m.workspaceCacheHours(); got != 12 {
		t.Errorf("应读到 12，实际 %g", got)
	}
}

// TestPurgeIdleWorkspaceCachesUsesTaskID 盯的是一个只在真库上才暴露的坑：
// 工作目录路径用 task.id，而 exploration_nodes 只有 exploration_id。
// explorations 与 tasks 是两个独立序列，两者 id 会错开 —— 拿 exploration_id
// 当目录名，轻则一个目录都匹配不到（清理器永远静默），重则删掉另一个任务的
// 工作区。这里刻意把两者的 id 造得不一样，并放一个 decoy 目录验证不会误伤。
func TestPurgeIdleWorkspaceCachesUsesTaskID(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("需要 PostgreSQL: %v", err)
	}
	defer m.pg.Close()

	const (
		taskID = 970001
		expID  = 970002 // 故意与 taskID 错开
		nodeID = 970003
	)
	if _, err := m.pg.Exec(`INSERT INTO explorations(id, description, goal) VALUES ($1,'retention-test','retention-test')`, expID); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	if _, err := m.pg.Exec(`INSERT INTO tasks(id, name, description, goal, exploration_id, status, updated_at)
		VALUES ($1,'retention-test','retention-test','retention-test',$2,'done', now()-interval '48 hours')`, taskID, expID); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
	if _, err := m.pg.Exec(`INSERT INTO exploration_nodes(id, exploration_id, kind, state, payload, completed_at)
		VALUES ($1,$2,'intent','done','{}'::jsonb, now()-interval '48 hours')`, nodeID, expID); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, nodeID)

	// 真目录：tasks/<taskID>/i<nodeID>，缓存 + 产出各一份
	real := filepath.Join(m.dir, "tasks", "970001", "i970003")
	mkFiles(t, real, 48*time.Hour, "node_modules/x.js", "cmd-output/scan.txt")
	// decoy：tasks/<expID>/i<nodeID>，如果代码拿 exploration_id 当目录名就会误删这里
	decoy := filepath.Join(m.dir, "tasks", "970002", "i970003")
	mkFiles(t, decoy, 48*time.Hour, "node_modules/x.js", "cmd-output/scan.txt")

	n, _, err := m.purgeIdleWorkspaceCaches(time.Hour)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n == 0 {
		t.Fatal("一个意图都没清理 —— SQL 没匹配到（很可能是把 exploration_id 当成了 task id）")
	}
	if exists(filepath.Join(real, "node_modules")) {
		t.Error("真实任务目录下的缓存没被清")
	}
	if !exists(filepath.Join(real, "cmd-output/scan.txt")) {
		t.Error("真实任务目录下的产出被误删")
	}
	if !exists(filepath.Join(decoy, "node_modules/x.js")) {
		t.Error("decoy 目录被动了 —— 说明拿 exploration_id 当成了 task id")
	}
}

// TestPruneWorkspaceDirRemovesScratchDirs 覆盖扩白名单那一条：解包/构建摊开的
// 过程目录整片清掉，证据目录整棵保留 —— 包括名字撞上白名单的 artifacts/rootfs。
func TestPruneWorkspaceDirRemovesScratchDirs(t *testing.T) {
	root := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, root, old,
		"rootfs/etc/passwd",
		"extract/setup/app.exe",
		"cft/chrome-linux64/chrome",
		"patches/www.anyaigc.ai.patch",
		"build/obj/main.o",
		"dist/app.bin",
		"tmp/scratch.txt",
		"cmd-output/scan.xml",           // 产出：不能碰
		"screenshots/login.png",         // 产出：不能碰
		"artifacts/rootfs/evidence.txt", // 证据目录里同名目录：整棵保留
		"releases/extract/bundle.bin",   // 同上
		"releases/pkg.tar.gz",           // 证据目录里的压缩包：保留
	)

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)
	if _, err := pruneWorkspaceDir(root, cacheCutoff, repoCutoff); err != nil {
		t.Fatalf("prune: %v", err)
	}

	for _, rel := range []string{"rootfs", "extract", "cft", "patches", "build", "dist", "tmp"} {
		if exists(filepath.Join(root, rel)) {
			t.Errorf("过程目录应被删除，却还在: %s", rel)
		}
	}
	for _, rel := range []string{
		"cmd-output/scan.xml",
		"screenshots/login.png",
		"artifacts/rootfs/evidence.txt",
		"releases/extract/bundle.bin",
		"releases/pkg.tar.gz",
	} {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("证据/产出被误删: %s", rel)
		}
	}
}

// TestPruneWorkspaceDirWorkUsesLongerWindow：work/ 是干活目录，比缓存更接近产出。
// 6 小时内刚写过的不能被清，静默满 24 小时的才动。
func TestPruneWorkspaceDirWorkUsesLongerWindow(t *testing.T) {
	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)

	fresh := t.TempDir()
	mkFiles(t, fresh, time.Hour, "work/new-api", "cmd-output/x.txt")
	if _, err := pruneWorkspaceDir(fresh, cacheCutoff, repoCutoff); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !exists(filepath.Join(fresh, "work/new-api")) {
		t.Error("1 小时前刚写过的 work/ 被删了 —— 静默期没生效")
	}

	stale := t.TempDir()
	mkFiles(t, stale, 48*time.Hour, "work/new-api")
	if _, err := pruneWorkspaceDir(stale, cacheCutoff, repoCutoff); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if exists(filepath.Join(stale, "work")) {
		t.Error("静默 48 小时的 work/ 应该被清掉")
	}
}

// TestCoreDumpPruned：core dump 按「文件名 + 体积下限」识别，小文件和名字
// 只是沾边的都不动。
func TestCoreDumpPruned(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	writeSized := func(rel string, size int64) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	writeSized("core", 20<<20)              // 真转储：删
	writeSized("core.4123", 20<<20)         // 带 pid：删
	writeSized("i10784/crash.core", 20<<20) // 后缀式：删
	writeSized("small/core", 1<<20)         // 体积不够：留
	writeSized("notes/core.txt", 20<<20)    // 名字不匹配：留

	if _, err := pruneWorkspaceDir(root, time.Now().Add(-6*time.Hour), time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, rel := range []string{"core", "core.4123", "i10784/crash.core"} {
		if exists(filepath.Join(root, rel)) {
			t.Errorf("core dump 应被删除，却还在: %s", rel)
		}
	}
	for _, rel := range []string{"small/core", "notes/core.txt"} {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("非 core dump 被误删: %s", rel)
		}
	}
}

// TestScanWorkspaceDirMatchesPrune 钉住「预览」与「执行」同源：
// 扫描清单里列的字节，必须等于真删之后释放的字节。页面上的可回收数字就是
// 这份清单加起来的，两者一旦分叉，用户会看到「说好 3.2G 只删掉 800M」。
func TestScanWorkspaceDirMatchesPrune(t *testing.T) {
	root := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, root, old,
		"repos/some-project/src/main.go",      // source（24h 窗口）
		"clone/.git/objects/pack/pack-a.pack", // source（6h 窗口）
		"node_modules/left-pad/index.js",      // cache
		"work/build/out.bin",                  // scratch（24h 窗口）
		"rootfs/etc/passwd",                   // scratch（6h 窗口）
		"pkg/app.tar.gz",                      // archive
		"cmd-output/scan.xml",                 // 产出：不计入、不删除
		"artifacts/repos/keep.bin",            // 证据：不计入、不删除
	)

	cacheCutoff := time.Now().Add(-6 * time.Hour)
	repoCutoff := time.Now().Add(-24 * time.Hour)
	sc := scanWorkspaceDir(root, cacheCutoff, repoCutoff)
	byCat := sc.BytesByCategory()

	var planned int64
	for _, b := range byCat {
		planned += b
	}
	if planned <= 0 {
		t.Fatal("扫描没算出任何可回收内容")
	}
	if byCat[reclaimSource] <= 0 || byCat[reclaimCache] <= 0 ||
		byCat[reclaimScratch] <= 0 || byCat[reclaimArchive] <= 0 {
		t.Fatalf("类别覆盖不全: %+v", byCat)
	}

	freed, err := pruneWorkspaceDir(root, cacheCutoff, repoCutoff)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if freed != planned {
		t.Fatalf("扫描清单 %d 字节，实际释放 %d 字节 —— 预览与执行分叉了", planned, freed)
	}
	for _, rel := range []string{"cmd-output/scan.xml", "artifacts/repos/keep.bin"} {
		if !exists(filepath.Join(root, rel)) {
			t.Errorf("产出/证据被误删: %s", rel)
		}
	}
}

// TestScanWorkspaceDirSkipsFreshContent：静默期内的内容既不进清单，也不会被删。
func TestScanWorkspaceDirSkipsFreshContent(t *testing.T) {
	root := t.TempDir()
	mkFiles(t, root, time.Hour, "repos/fresh/src/main.go", "node_modules/x/y.js")
	sc := scanWorkspaceDir(root, time.Now().Add(-6*time.Hour), time.Now().Add(-24*time.Hour))
	if len(sc.Items) != 0 {
		t.Fatalf("1 小时前写过的东西不该进可回收清单: %+v", sc.Items)
	}
	if sc.Total <= 0 {
		t.Fatal("总量应该照样统计出来")
	}
}
func TestOrphanTaskDirs(t *testing.T) {
	tasksDir := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, tasksDir, old,
		"1/i10/work/a.txt", // 库里还有
		"2/i20/work/a.txt", // 孤儿
		"3/i30/work/a.txt", // 孤儿但刚写过
		"7/i70/work/a.txt", // 内存里在跑
	)
	mkFiles(t, tasksDir, time.Hour, "3/i30/work/b.txt")
	if err := os.MkdirAll(filepath.Join(tasksDir, "tmp-upload"), 0o755); err != nil {
		t.Fatal(err)
	}

	live := map[string]bool{"1": true}
	got := orphanTaskDirs(tasksDir, live, time.Now().Add(-6*time.Hour), func(id string) bool {
		return id == "7"
	})
	var names []string
	for _, p := range got {
		names = append(names, filepath.Base(p))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "2" {
		t.Fatalf("孤儿目录判定错了：%v（期望只有 2）", names)
	}
}

func TestFilterReclaimableItemsCoversCustomSubdirsAndProtectsActive(t *testing.T) {
	root := t.TempDir()
	old := 48 * time.Hour
	mkFiles(t, root, old,
		"i100/downloads/release.zip",     // terminal canonical intent
		"i200/repos/app/main.go",         // active canonical intent (must protect)
		"irelease/downloads/big.deb",     // agent custom subdir (reclaimable)
		"igitfull/repos/proj/main.go",    // agent custom subdir (reclaimable)
		"artifacts/downloads/keep.zip",   // evidence dir (must protect)
		"output/downloads/keep2.zip",     // output dir (must protect)
		"downloads/root_level.bin",       // task root level (must protect)
	)

	sc := scanWorkspaceDir(root, time.Now().Add(-6*time.Hour), time.Now().Add(-24*time.Hour))
	got := filterReclaimableItems(root, sc.Items, map[string]bool{"i100": true}, map[string]bool{"i200": true})

	var rels []string
	for _, it := range got {
		rel, _ := filepath.Rel(root, it.Path)
		rels = append(rels, filepath.ToSlash(rel))
	}
	sort.Strings(rels)
	want := "i100/downloads,igitfull/repos,irelease/downloads"
	if strings.Join(rels, ",") != want {
		t.Fatalf("filterReclaimableItems = %v, want %s", rels, want)
	}
}

func TestScanWorkspaceDirSubentryCleanupWhileActiveSiblingWrites(t *testing.T) {
	root := t.TempDir()
	// work/ 下两个已静默仓库 + 一个正在写入的新仓库：应只回收已静默的两个，保留活跃仓库。
	mkFiles(t, root, 2*time.Hour,
		"work/repo-old-1/src/a.go",
		"work/repo-old-2/src/b.go",
		"repos/stale-proj/main.py",
		"downloads/old-pkg.zip",
	)
	mkFiles(t, root, 0,
		"work/repo-active/src/c.go",
		"repos/active-proj/main.py",
		"downloads/active-pkg.zip",
	)

	cutoff := time.Now().Add(-30 * time.Minute)
	sc := scanWorkspaceDir(root, cutoff, cutoff)
	freed, err := applyWorkspaceReclaim(sc.Items)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if freed <= 0 {
		t.Fatal("expected positive freed bytes for idle subentries")
	}

	for _, gone := range []string{"work/repo-old-1", "work/repo-old-2", "repos/stale-proj", "downloads/old-pkg.zip"} {
		if exists(filepath.Join(root, gone)) {
			t.Errorf("已过静默期的子项应被回收，却还在: %s", gone)
		}
	}
	for _, kept := range []string{"work/repo-active/src/c.go", "repos/active-proj/main.py", "downloads/active-pkg.zip"} {
		if !exists(filepath.Join(root, kept)) {
			t.Errorf("正在写入的活跃子项被误删: %s", kept)
		}
	}
}

func TestPurgeStaleTmpFiles(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	writeSized := func(name string, size int64, mtime time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	writeSized("gitlog_78.txt", 40<<20, old)        // >32MB 且过期 -> 删
	writeSized("fresh_big.txt", 40<<20, time.Now()) // >32MB 但新鲜 -> 留
	writeSized("small_old.txt", 1<<20, old)         // <32MB -> 留
	mkFiles(t, dir, 2*time.Hour, "playwright_chromiumdev_profile-old/Cache/data")
	mkFiles(t, dir, 0, "playwright_chromiumdev_profile-fresh/Cache/data")
	mkFiles(t, dir, 2*time.Hour, "other-dir/file.txt")

	n, freed := purgeStaleTmpFiles(dir, time.Hour)
	if n != 2 || freed <= 40<<20 {
		t.Fatalf("purgeStaleTmpFiles = (%d, %d), want (2, >%d)", n, freed, 40<<20)
	}
	if exists(filepath.Join(dir, "gitlog_78.txt")) {
		t.Error("过期大临时文件未被清理")
	}
	if exists(filepath.Join(dir, "playwright_chromiumdev_profile-old")) {
		t.Error("过期 playwright profile 目录未被清理")
	}
	for _, kept := range []string{"fresh_big.txt", "small_old.txt", "playwright_chromiumdev_profile-fresh/Cache/data", "other-dir/file.txt"} {
		if !exists(filepath.Join(dir, kept)) {
			t.Errorf("不该删的临时条目被误删: %s", kept)
		}
	}
}

func TestPurgeExpiredWorkerTranscriptsProtectsMainPlannerAndConv(t *testing.T) {
	dir := t.TempDir()
	old := 40 * 24 * time.Hour
	fresh := 2 * 24 * time.Hour
	mkFiles(t, dir, old,
		"exp12-worker-i99.jsonl",                // 过期 worker 明细 -> 删
		"exp12-worker-i99/sidechain.jsonl",      // 过期 worker sidechain 目录 -> 删
		"exp12-main.jsonl",                      // 主对话 -> 严禁删除
		"exp12-planner.jsonl",                   // planner -> 严禁删除
		"conv-88.jsonl",                         // 普通会话 -> 严禁删除
		"exp12-btw-abc.jsonl",                   // side question -> 严禁删除
	)
	mkFiles(t, dir, fresh,
		"exp12-worker-i100.jsonl",               // 未过期 worker -> 留
	)

	cutoff := time.Now().AddDate(0, 0, -30)
	n, freed := purgeExpiredWorkerTranscriptsInDir(dir, cutoff)
	if n != 2 || freed <= 0 {
		t.Fatalf("purgeExpiredWorkerTranscriptsInDir = (%d, %d), want n=2 freed>0", n, freed)
	}
	for _, gone := range []string{"exp12-worker-i99.jsonl", "exp12-worker-i99"} {
		if exists(filepath.Join(dir, gone)) {
			t.Errorf("过期 worker transcript 应被清理，却还在: %s", gone)
		}
	}
	for _, kept := range []string{"exp12-main.jsonl", "exp12-planner.jsonl", "conv-88.jsonl", "exp12-btw-abc.jsonl", "exp12-worker-i100.jsonl"} {
		if !exists(filepath.Join(dir, kept)) {
			t.Errorf("主对话/未过期 transcript 被误删: %s", kept)
		}
	}
}
