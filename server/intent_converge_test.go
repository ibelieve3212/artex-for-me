package server

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// 这一组只测「记录怎么生成、怎么写」，不连数据库：收敛什么时候触发由 SQL 决定，
// 记录里放什么全在这里。分开测，取舍才说得清楚。

// TestBuildIntentRecordManifest 钉住记录的核心取舍：
// 派生目录只记一行聚合，脚本全文留下，二进制只记元数据，core 能被认出来。
func TestBuildIntentRecordManifest(t *testing.T) {
	dataDir := t.TempDir()
	intent := filepath.Join(dataDir, "tasks", "7", "i70")
	mkFiles(t, intent, 48*time.Hour, // 48 小时前
		"work/build/out.bin",
		"cmd-output/scan.txt",
		"screenshots/login.png",
	)
	// 脚本要带内容，验证「脚本全文」这条规则
	script := filepath.Join(intent, "exploit.py")
	if err := os.WriteFile(script, []byte("print('poc')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// core dump：体积过线才认
	core := filepath.Join(intent, "core")
	fh, err := os.Create(core)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(20 << 20); err != nil {
		fh.Close()
		t.Fatal(err)
	}
	fh.Close()

	m := &Manager{dir: dataDir}
	doc, err := m.buildIntentRecord(convergeCandidate{
		taskID: 7, intentID: 70, state: "done", summary: "扫了一个接口", completed: time.Now(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	if doc.Version != recordSchemaVersion || doc.IntentID != 70 {
		t.Fatalf("文档头不对: %+v", doc)
	}
	if len(doc.Derived) != 1 || doc.Derived[0].Path != "work" || doc.Derived[0].Category != "scratch" {
		t.Fatalf("派生目录聚合不对: %+v", doc.Derived)
	}

	byPath := map[string]recordFile{}
	for _, f := range doc.Files {
		byPath[f.Path] = f
	}
	if f, ok := byPath["exploit.py"]; !ok || f.Kind != "script" || f.Content == "" {
		t.Errorf("脚本应当全文留下: %+v", f)
	}
	if f, ok := byPath["core"]; !ok || f.Kind != "core" {
		t.Errorf("core dump 没被认出来: %+v", f)
	}
	if f, ok := byPath["screenshots/login.png"]; !ok || f.Kind == "script" {
		t.Errorf("二进制不该被当成脚本: %+v", f)
	}
	// 派生目录里的文件不逐条登记 —— 那正是要删的东西
	if _, ok := byPath["work/build/out.bin"]; ok {
		t.Error("派生目录里的文件被逐条登记了，记录会白白变大")
	}
}

// TestWriteIntentRecordRoundTrip：写出来的必须能被读回，且是原子替换。
func TestWriteIntentRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := recordPath(dir, 7, 70)
	doc := intentRecordDoc{Version: recordSchemaVersion, TaskID: 7, IntentID: 70, Summary: "s"}
	n, err := writeIntentRecord(path, doc)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n <= 0 {
		t.Fatal("记录文件大小应当大于 0")
	}
	if exists(path + ".tmp") {
		t.Error("临时文件没清干净")
	}

	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	var got intentRecordDoc
	if err := json.NewDecoder(gz).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Version != recordSchemaVersion || got.IntentID != 70 {
		t.Fatalf("读回来的内容不对: %+v", got)
	}
}

// TestRemovePathKeepingData：delete 模式收敛时，下载的表格 / JSON 等目标数据
// 保留在原路径下（别的 worker 还能读原文），缓存目录与源码副本整棵照删。
func TestRemovePathKeepingData(t *testing.T) {
	dir := t.TempDir()
	mkFiles(t, dir, 0,
		"users.csv",
		"downloads/export.json",
		"downloads/old.zip",
		"work/report.csv",
		"work/poc.py",
		"repos/app/package.json",
		"node_modules/pkg/package.json",
		"cloned-repo/.git/config",
		"cloned-repo/data.json",
	)
	freed, kept, err := removePathKeepingData(dir)
	if err != nil {
		t.Fatalf("removePathKeepingData: %v", err)
	}
	if kept != 3 {
		t.Errorf("应保留 3 个数据文件，实际 %d", kept)
	}
	if freed <= 0 {
		t.Error("应报告释放字节数")
	}
	for _, p := range []string{"users.csv", "downloads/export.json", "work/report.csv"} {
		if !exists(filepath.Join(dir, p)) {
			t.Errorf("目标数据被误删: %s", p)
		}
	}
	for _, p := range []string{"downloads/old.zip", "work/poc.py", "repos", "node_modules", "cloned-repo"} {
		if exists(filepath.Join(dir, p)) {
			t.Errorf("应被删掉的内容还在: %s", p)
		}
	}
}

// TestBuildIntentRecordListsDerivedDataFiles：派生目录里的数据文件要进文件清单，
// 记录里才有路径让其他 worker 找到原文。
func TestBuildIntentRecordListsDerivedDataFiles(t *testing.T) {
	dataDir := t.TempDir()
	intent := filepath.Join(dataDir, "tasks", "7", "i70")
	mkFiles(t, intent, 48*time.Hour, "downloads/users.csv", "downloads/tool.zip")

	m := &Manager{dir: dataDir}
	doc, err := m.buildIntentRecord(convergeCandidate{taskID: 7, intentID: 70, state: "done", completed: time.Now()})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if doc.Workspace != intent {
		t.Errorf("workspace 字段不对: %q", doc.Workspace)
	}
	byPath := map[string]recordFile{}
	for _, f := range doc.Files {
		byPath[f.Path] = f
	}
	if f, ok := byPath["downloads/users.csv"]; !ok || f.Content == "" {
		t.Errorf("派生目录里的数据文件应登记且带内容: %+v", f)
	}
	if _, ok := byPath["downloads/tool.zip"]; ok {
		t.Error("压缩包不是目标数据，不该逐条登记")
	}
}

// TestWorkspaceHeldOpen：有进程 cwd 落在目录里时必须判真。
func TestWorkspaceHeldOpen(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("只有 Linux 有 /proc")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if !workspaceHeldOpen(dir) {
		t.Fatal("当前进程就站在这个目录里，应当判为占用")
	}
	other := t.TempDir()
	if workspaceHeldOpen(other) {
		t.Fatal("空目录不该判为占用")
	}
}
