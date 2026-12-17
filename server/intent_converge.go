package server

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ── 意图收敛：worker 干完活之后，把它留下的痕迹收成一份记录，再决定删不删 ──────
//
// 和「按时间猜没人用了」的例行清理不同，这里的触发条件是**这个意图自己结束了**
// （done / blocked / exhausted / stopped），跟它所属的任务还在不在跑无关。
//
// 顺序是固定的，不允许反过来：
//
//	扫描 → 生成记录 → 记录落盘并校验 → 才动删除
//
// 删除不可逆、记录可重试，所以任何一步失败都停在这里，下一轮重来。
//
// 记录内容的取舍：结论性数据（意图摘要、fact、finding、可复用脚本、文件清单）
// 进记录；派生目录（源码副本、解包、构建、临时）只记一行聚合，因为它本来就是
// 要删的、而且一条命令就能重建。这样一份记录通常只有几十 KB。

const (
	settingCleanupMode         = "tasks.cleanup_mode"
	settingCleanupDelay        = "tasks.cleanup_delay_seconds"
	settingRecordRetentionDays = "tasks.record_retention_days"
	defaultCleanupMode         = "record" // 默认只记录、不删除；观察够了再切 delete
	defaultCleanupDelaySeconds = 1800     // 默认 30 分钟，给接力 worker 留足读取上一轮脚本/日志的窗口
	defaultRecordRetentionDays = 30
	cleanupModeRecord          = "record"
	cleanupModeDelete          = "delete"
	convergeBatchLimit         = 100
	// 任务根目录收敛更贵（要数整棵 planner 工作区），每轮少做一点。
	convergeTaskRootBatch       = 20
	recordScriptMaxBytes  int64 = 2 << 20
	recordTextFullMax     int64 = 512 << 10
	recordTextHeadBytes         = 4 << 10
	recordHashMaxBytes    int64 = 1 << 20
	recordDetailLimit           = 2000
	// recordContentBudget 是一份记录里所有内嵌内容（脚本全文 + 文本全文）的总预算。
	// 单文件各自有限额，但 2000 个 512 KB 的文本拼起来就是 1 GB —— 记录本身
	// 会变成新的磁盘炸弹。超预算后只留清单，不再带内容。
	recordContentBudget int64 = 8 << 20
	recordKindIntent          = "intent"
	recordKindTaskRoot        = "task_root"
)

// cleanupMode 返回 record / delete。非法值一律回落 record ——
// 「配置写错」绝不能变成「把东西删了」。
func (m *Manager) cleanupMode() string {
	if m == nil || m.pg == nil {
		return defaultCleanupMode
	}
	v, ok, err := m.pg.GetSetting(settingCleanupMode)
	if err != nil || !ok {
		return defaultCleanupMode
	}
	switch strings.TrimSpace(v) {
	case cleanupModeDelete:
		return cleanupModeDelete
	default:
		return cleanupModeRecord
	}
}

func (m *Manager) SetCleanupMode(mode string) error {
	if mode != cleanupModeDelete {
		mode = cleanupModeRecord
	}
	return m.pg.SetSetting(settingCleanupMode, mode)
}

func (m *Manager) cleanupDelay() time.Duration {
	secs := defaultCleanupDelaySeconds
	if m != nil && m.pg != nil {
		if v, ok, err := m.pg.GetSetting(settingCleanupDelay); err == nil && ok {
			if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n >= 0 && n <= 86400 {
				secs = n
			}
		}
	}
	return time.Duration(secs) * time.Second
}

func (m *Manager) SetCleanupDelay(seconds int) error {
	if seconds < 0 {
		seconds = 0
	}
	if seconds > 86400 {
		seconds = 86400
	}
	return m.pg.SetSetting(settingCleanupDelay, strconv.Itoa(seconds))
}

func (m *Manager) recordRetentionDays() int {
	days := defaultRecordRetentionDays
	if m != nil && m.pg != nil {
		if v, ok, err := m.pg.GetSetting(settingRecordRetentionDays); err == nil && ok {
			if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n >= 0 && n <= 3650 {
				days = n
			}
		}
	}
	return days
}

func (m *Manager) SetRecordRetentionDays(days int) error {
	if days < 0 {
		days = 0
	}
	if days > 3650 {
		days = 3650
	}
	return m.pg.SetSetting(settingRecordRetentionDays, strconv.Itoa(days))
}

// ── 记录文档 ──────────────────────────────────────────────────────────────────

type recordFact struct {
	ID      int64           `json:"id"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type recordFinding struct {
	ID       int64  `json:"id"`
	Name     string `json:"name,omitempty"`
	Severity string `json:"severity,omitempty"`
	Status   string `json:"status,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

type recordFile struct {
	Path      string    `json:"path"`
	Kind      string    `json:"kind"` // script | text | binary | core
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mtime"`
	SHA256    string    `json:"sha256,omitempty"`
	Content   string    `json:"content,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
}

// recordDerived 是派生目录的聚合行：这些目录本来就是要删的，逐文件登记是噪音。
type recordDerived struct {
	Path     string `json:"path"`
	Category string `json:"category"`
	Size     int64  `json:"size"`
	Files    int    `json:"files"`
}

type recordTotals struct {
	Files   int   `json:"files"`
	Bytes   int64 `json:"bytes"`
	Derived int64 `json:"derived_bytes"`
}

type intentRecordDoc struct {
	Version       int             `json:"version"`
	Kind          string          `json:"kind,omitempty"` // intent | task_root
	TaskID        int64           `json:"task_id"`
	IntentID      int64           `json:"intent_id"`
	State         string          `json:"state"`
	BlockedReason string          `json:"blocked_reason,omitempty"`
	Summary       string          `json:"summary"`
	CompletedAt   time.Time       `json:"completed_at"`
	GeneratedAt   time.Time       `json:"generated_at"`
	// Workspace 是意图工作区的绝对路径。工作区被收敛删除后，目标数据文件
	// （表格 / JSON 等）仍保留在这里，按 files[].path 拼上它就是原文路径。
	Workspace string          `json:"workspace,omitempty"`
	Facts     []recordFact    `json:"facts,omitempty"`
	Findings  []recordFinding `json:"findings,omitempty"`
	Files     []recordFile    `json:"files,omitempty"`
	Derived   []recordDerived `json:"derived,omitempty"`
	Totals    recordTotals    `json:"totals"`
	Degraded  bool            `json:"degraded"`
	Note      string          `json:"note,omitempty"`
}

const recordSchemaVersion = 1

// recordRoot 是记录落盘的位置：与工作区同盘，确保 rename 是原子的。
func recordRoot(dataDir string) string {
	return filepath.Join(dataDir, "intent-records")
}

func recordPath(dataDir string, taskID, intentID int64) string {
	return filepath.Join(recordRoot(dataDir), strconv.FormatInt(taskID, 10),
		"i"+strconv.FormatInt(intentID, 10)+".json.gz")
}

// scriptExtensions 是「可复用产出」的白名单。判定宁宽勿窄：脚本是记录里
// 最有残值的东西，多认几个后缀的代价远小于把一个 PoC 当普通文本截断。
var scriptExtensions = map[string]bool{
	".py": true, ".go": true, ".sh": true, ".bash": true, ".js": true, ".ts": true,
	".php": true, ".rb": true, ".pl": true, ".ps1": true, ".java": true, ".c": true,
	".cpp": true, ".rs": true, ".lua": true, ".yml": true, ".yaml": true, ".json": true,
	".http": true, ".txt": false, // txt 不算脚本
}

func looksLikeScript(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if scriptExtensions[ext] {
		return true
	}
	return false
}

// isTextBytes 用「有没有 NUL」判文本，够用且便宜。
func isTextBytes(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return false
		}
	}
	return true
}

// buildIntentRecord 把一个意图目录扫成记录文档。不删除任何东西。
func (m *Manager) buildIntentRecord(cand convergeCandidate) (intentRecordDoc, error) {
	doc := intentRecordDoc{
		Version:       recordSchemaVersion,
		Kind:          recordKindIntent,
		TaskID:        cand.taskID,
		IntentID:      cand.intentID,
		State:         cand.state,
		BlockedReason: cand.reason,
		Summary:       cand.summary,
		CompletedAt:   cand.completed,
		GeneratedAt:   time.Now(),
	}

	// facts / findings 走现有的结构化数据，不复制、不重写。
	// pg 为 nil 时（单测里只关心文件清单）跳过，别让记录生成依赖数据库。
	if m.pg != nil {
		if facts, err := m.loadIntentFacts(cand.taskID, cand.intentID); err == nil {
			doc.Facts = facts
		}
		if findings, err := m.loadTaskFindings(cand.taskID); err == nil {
			doc.Findings = findings
		}
	}

	dir := filepath.Join(m.dir, "tasks", strconv.FormatInt(cand.taskID, 10),
		"i"+strconv.FormatInt(cand.intentID, 10))
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		doc.Degraded = true
		doc.Note = "工作区不存在，只保留了结论部分"
		return doc, nil
	}
	doc.Workspace = dir

	entries, err := os.ReadDir(dir)
	if err != nil {
		return doc, err
	}
	for _, entry := range entries {
		abs := filepath.Join(dir, entry.Name())
		rel := entry.Name()
		if entry.IsDir() {
			if cat := derivedCategory(entry.Name()); cat != "" {
				// 派生目录：缓存/源码副本只记聚合。但里面可能混着要保留的目标数据
				// （下载的表格 / JSON 等）：它们不删，逐条登记进文件清单，
				// 别的 worker 才能按记录里的路径找到原文。
				size := pathSize(abs)
				doc.Derived = append(doc.Derived, recordDerived{
					Path: rel, Category: cat, Size: size, Files: countFiles(abs),
				})
				doc.Totals.Derived += size
				collectDataFiles(dir, abs, &doc)
				continue
			}
			collectRecordFiles(dir, abs, &doc)
			continue
		}
		if f, ok := describeRecordFile(abs, rel); ok {
			doc.Files = append(doc.Files, f)
		}
	}
	sort.SliceStable(doc.Files, func(i, j int) bool {
		return filePriority(doc.Files[i]) < filePriority(doc.Files[j])
	})
	doc.Totals.Files = len(doc.Files)
	for _, f := range doc.Files {
		doc.Totals.Bytes += f.Size
	}
	if doc.Totals.Files > recordDetailLimit {
		doc.Degraded = true
		doc.Note = fmt.Sprintf("文件数超过 %d，只登记了前 %d 个", recordDetailLimit, recordDetailLimit)
	}
	return doc, nil
}

// filePriority 决定记录预算先花在谁身上：脚本 → 小文本 → 其他。
func filePriority(f recordFile) int {
	switch f.Kind {
	case "script":
		return 0
	case "core":
		return 1
	case "text":
		return 2
	default:
		return 3
	}
}

func derivedCategory(name string) string {
	switch {
	case workspaceRepoNames[name]:
		return "source"
	case workspaceScratchNames[name], workspaceWorkNames[name]:
		return "scratch"
	case workspaceCacheNames[name] || strings.HasSuffix(name, "_layers"):
		return "cache"
	}
	return ""
}

func countFiles(root string) int {
	n := 0
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// collectRecordFiles 递归登记普通文件，超过上限就停。base 是意图目录，
// 用来把绝对路径折成记录里可读的相对路径。
func collectRecordFiles(base, root string, doc *intentRecordDoc) {
	if len(doc.Files) >= recordDetailLimit {
		return
	}
	budget := recordContentBudget
	for _, f := range doc.Files {
		budget -= int64(len(f.Content))
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if len(doc.Files) >= recordDetailLimit {
			return filepath.SkipAll
		}
		rel, relErr := filepath.Rel(base, p)
		if relErr != nil {
			rel = p
		}
		// 记录是要给别的程序和模型读的，路径统一用 /，不跟随宿主平台。
		if f, ok := describeRecordFile(p, filepath.ToSlash(rel)); ok {
			// 内容预算用完之后只留清单：清单是「有什么」，内容是「长什么样」，
			// 预算不够时保清单。
			if budget <= 0 {
				f.Content = ""
				f.Truncated = true
			} else {
				budget -= int64(len(f.Content))
			}
			doc.Files = append(doc.Files, f)
		}
		return nil
	})
}

// collectDataFiles 递归登记派生目录里要保留的目标数据文件（表格 / JSON 等）。
// 这些文件不会随工作区删除，记录里登记后别的 worker 才能按路径找到原文。
func collectDataFiles(base, root string, doc *intentRecordDoc) {
	if len(doc.Files) >= recordDetailLimit {
		return
	}
	budget := recordContentBudget
	for _, f := range doc.Files {
		budget -= int64(len(f.Content))
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (isRebuildableDirName(d.Name()) || isSourceCopyDir(p)) {
				return filepath.SkipDir
			}
			return nil
		}
		if len(doc.Files) >= recordDetailLimit {
			return filepath.SkipAll
		}
		if !isWorkspaceDataFile(d.Name()) {
			return nil
		}
		rel, relErr := filepath.Rel(base, p)
		if relErr != nil {
			rel = p
		}
		f, ok := describeRecordFile(p, filepath.ToSlash(rel))
		if !ok {
			return nil
		}
		if budget <= 0 {
			f.Content = ""
			f.Truncated = true
		} else {
			budget -= int64(len(f.Content))
		}
		doc.Files = append(doc.Files, f)
		return nil
	})
}

// removePathKeepingData 删除 p 下除「目标数据文件」以外的一切，返回释放的字节数
// 和保留下来的数据文件数。
//
// 下载/导出的表格、JSON、数据库等数据不是一条命令能重建的缓存 —— 删了其他
// worker 就再也拿不到原文。它们留在原路径下，记录里的相对路径依然有效。
// 源码副本 / 缓存目录（node_modules、repos、带 .git 的克隆）整棵照删：
// 里面的 json 是依赖清单，不是目标数据。
func removePathKeepingData(p string) (freed int64, kept int, err error) {
	info, statErr := os.Lstat(p)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return 0, 0, nil
		}
		return 0, 0, statErr
	}
	if !info.IsDir() {
		if isWorkspaceDataFile(info.Name()) {
			return 0, 1, nil
		}
		if rmErr := os.Remove(p); rmErr != nil && !os.IsNotExist(rmErr) {
			return 0, 0, rmErr
		}
		return info.Size(), 0, nil
	}
	if isRebuildableDirName(info.Name()) || isSourceCopyDir(p) {
		sz := pathSize(p)
		if rmErr := os.RemoveAll(p); rmErr != nil {
			return 0, 0, rmErr
		}
		return sz, 0, nil
	}
	entries, readErr := os.ReadDir(p)
	if readErr != nil {
		return 0, 0, readErr
	}
	for _, e := range entries {
		f, k, subErr := removePathKeepingData(filepath.Join(p, e.Name()))
		freed += f
		kept += k
		if subErr != nil && err == nil {
			err = subErr
		}
	}
	if kept == 0 {
		// 子树里没有要保留的数据：剩下的空壳目录一起删掉。
		_ = os.RemoveAll(p)
	}
	return freed, kept, err
}

// describeRecordFile 生成一个文件的记录条目，按大小决定内容留多少。
func describeRecordFile(abs, rel string) (recordFile, bool) {
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return recordFile{}, false
	}
	f := recordFile{Path: rel, Size: info.Size(), ModTime: info.ModTime()}
	name := strings.ToLower(filepath.Base(abs))

	head, _ := readHead(abs, recordTextHeadBytes)
	f.Kind = "binary"
	if isTextBytes(head) {
		f.Kind = "text"
		if looksLikeScript(info.Name()) {
			f.Kind = "script"
		}
	}
	if isCoreDump(name, info) {
		f.Kind = "core"
	}
	if info.Size() <= recordHashMaxBytes {
		if sum, hashErr := fileSHA256(abs); hashErr == nil {
			f.SHA256 = sum
		}
	}

	switch {
	case f.Kind == "script" && info.Size() <= recordScriptMaxBytes:
		if body, readErr := os.ReadFile(abs); readErr == nil {
			f.Content = string(body)
		}
	case f.Kind == "text" && isWorkspaceDataFile(info.Name()) && info.Size() <= recordScriptMaxBytes:
		// 目标数据（表格 / JSON 等）给到和脚本一样的 2MB 全文上限：
		// 它们不是靠「一条命令重建」的缓存，原文值得进记录。
		if body, readErr := os.ReadFile(abs); readErr == nil {
			f.Content = string(body)
		}
	case f.Kind == "text" && info.Size() <= recordTextFullMax:
		if body, readErr := os.ReadFile(abs); readErr == nil {
			f.Content = string(body)
		}
	case f.Kind == "text":
		f.Content = string(head)
		f.Truncated = info.Size() > int64(len(head))
	}
	return f, true
}

func readHead(path string, n int) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	buf := make([]byte, n)
	got, err := io.ReadFull(fh, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:got], nil
}

func fileSHA256(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeIntentRecord 原子落盘：临时文件 → fsync → rename。
// 文件存在即代表写完整，不会出现「半截记录被当成成功」。
func writeIntentRecord(path string, doc intentRecordDoc) (int64, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	gz := gzip.NewWriter(tmp)
	if err := json.NewEncoder(gz).Encode(doc); err != nil {
		cleanup()
		return 0, err
	}
	if err := gz.Close(); err != nil {
		cleanup()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if info, err := os.Stat(path); err == nil {
		return info.Size(), nil
	}
	return 0, nil
}

// workspaceHeldOpen 检查是否还有进程的当前目录落在 dir 里。
//
// 「终态 + 延迟 N 秒」只是时间猜测；工具的 Bash 超时会把进程挪到后台继续跑，
// 那种进程的 cwd 还指着工作区。删除前看一眼 /proc，比任何倒计时都可靠。
func workspaceHeldOpen(dir string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false // 非 Linux：没有 /proc，只能靠延迟
	}
	prefix := dir + string(os.PathSeparator)
	for _, e := range entries {
		if !e.IsDir() || !isAllDigits(e.Name()) {
			continue
		}
		cwd, linkErr := os.Readlink(filepath.Join("/proc", e.Name(), "cwd"))
		if linkErr != nil {
			continue
		}
		if cwd == dir || strings.HasPrefix(cwd, prefix) {
			return true
		}
	}
	return false
}

// convergeCandidate 是一个待收敛的意图。
type convergeCandidate struct {
	intentID  int64
	taskID    int64
	state     string
	reason    string
	summary   string
	completed time.Time
}

func (m *Manager) loadConvergeCandidates(cutoff time.Time) ([]convergeCandidate, error) {
	rows, err := m.pg.Query(`
		SELECT n.id, t.id, n.state, COALESCE(n.blocked_reason,''), n.payload,
		       COALESCE(n.completed_at, n.updated_at)
		FROM exploration_nodes n
		JOIN tasks t ON t.exploration_id = n.exploration_id
		WHERE t.deleted_at IS NULL AND n.kind='intent'
		  AND n.state IN ('done','blocked','exhausted','stopped')
		  AND COALESCE(n.completed_at, n.updated_at) < $1
		  AND NOT EXISTS (
		      SELECT 1 FROM intent_records r WHERE r.task_id=t.id AND r.intent_id=n.id
		  )
		ORDER BY n.id
		LIMIT $2`, cutoff, convergeBatchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []convergeCandidate
	for rows.Next() {
		var (
			c       convergeCandidate
			payload []byte
		)
		if err := rows.Scan(&c.intentID, &c.taskID, &c.state, &c.reason, &payload, &c.completed); err != nil {
			continue
		}
		var p struct {
			Summary string `json:"summary"`
			Text    string `json:"text"`
		}
		if len(payload) > 0 {
			_ = json.Unmarshal(payload, &p)
		}
		c.summary = p.Summary
		if c.summary == "" {
			c.summary = p.Text
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (m *Manager) loadIntentFacts(taskID, intentID int64) ([]recordFact, error) {
	rows, err := m.pg.Query(`
		SELECT n.id, n.payload FROM exploration_nodes n
		JOIN tasks t ON t.exploration_id = n.exploration_id
		WHERE t.id=$1 AND n.kind='fact' AND n.payload->>'intent_id' = $2
		ORDER BY n.id LIMIT 200`, taskID, strconv.FormatInt(intentID, 10))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recordFact
	for rows.Next() {
		var (
			id      int64
			payload []byte
		)
		if err := rows.Scan(&id, &payload); err != nil {
			continue
		}
		out = append(out, recordFact{ID: id, Payload: json.RawMessage(payload)})
	}
	return out, rows.Err()
}

func (m *Manager) loadTaskFindings(taskID int64) ([]recordFinding, error) {
	rows, err := m.pg.Query(`
		SELECT id, COALESCE(name,''), COALESCE(severity,''), COALESCE(status,''), COALESCE(summary,'')
		FROM findings WHERE task_id=$1 ORDER BY id LIMIT 200`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recordFinding
	for rows.Next() {
		var f recordFinding
		if err := rows.Scan(&f.ID, &f.Name, &f.Severity, &f.Status, &f.Summary); err != nil {
			continue
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// recordSearchText 拼一份可检索文本：摘要 + fact 摘要 + 文件路径。
// intent_recall 靠它命中，不必解压每个 json.gz。
func recordSearchText(doc intentRecordDoc) string {
	var b strings.Builder
	b.WriteString(doc.Summary)
	b.WriteString("\n")
	for _, f := range doc.Facts {
		b.Write(f.Payload)
		b.WriteString("\n")
	}
	for _, f := range doc.Files {
		b.WriteString(f.Path)
		b.WriteString("\n")
	}
	for _, d := range doc.Derived {
		b.WriteString(d.Path)
		b.WriteString("\n")
	}
	s := b.String()
	if len(s) > 8192 {
		s = s[:8192]
	}
	return strings.ToValidUTF8(s, "")
}

// convergeOnce 跑一轮：记录 → 落盘 → 入库 →（delete 模式下）删除。
//
// maxRecords 是本轮最多「真正生成记录」的个数。工作区已经不存在的意图不占这个
// 名额 —— 它们只需要落一行「已跳过」把重试断掉，成本是一次 stat 加一条插入。
// 存量回填时靠这一点才能在一轮里把上万条空工作区清干净。
func (m *Manager) convergeOnce(ctx context.Context, maxRecords int) (records int, skipped int, freed int64, err error) {
	if m == nil || m.pg == nil || m.dir == "" {
		return 0, 0, 0, nil
	}
	if maxRecords <= 0 {
		maxRecords = convergeBatchLimit
	}
	cutoff := time.Now().Add(-m.cleanupDelay())
	mode := m.cleanupMode()

	for pass := 0; pass < 64 && records < maxRecords; pass++ {
		cands, loadErr := m.loadConvergeCandidates(cutoff)
		if loadErr != nil {
			return records, skipped, freed, loadErr
		}
		if len(cands) == 0 {
			break
		}
		processed := 0
		for _, c := range cands {
			if records >= maxRecords {
				break
			}
			dir := filepath.Join(m.dir, "tasks", strconv.FormatInt(c.taskID, 10),
				"i"+strconv.FormatInt(c.intentID, 10))
			if _, statErr := os.Stat(dir); statErr != nil {
				// 工作区早就没了（存量回填的绝大多数）。不生成记录，只断掉重试。
				row := db.IntentRecord{
					TaskID: c.taskID, IntentID: c.intentID, Kind: recordKindIntent, State: c.state,
					Summary: c.summary, Missing: true,
					Error: "工作区不存在，已跳过", CompletedAt: &c.completed,
				}
				if saveErr := m.pg.SaveIntentRecord(ctx, row); saveErr != nil {
					return records, skipped, freed, saveErr
				}
				skipped++
				processed++
				continue
			}

			doc, buildErr := m.buildIntentRecord(c)
			path := recordPath(m.dir, c.taskID, c.intentID)
			row := db.IntentRecord{
				TaskID: c.taskID, IntentID: c.intentID, Kind: recordKindIntent, State: c.state,
				Summary: c.summary, RecordPath: path,
				FileCount: doc.Totals.Files, TotalBytes: doc.Totals.Bytes,
				Degraded: doc.Degraded, CompletedAt: &c.completed,
			}
			if buildErr != nil {
				row.Error = buildErr.Error()
				_ = m.pg.SaveIntentRecord(ctx, row)
				processed++
				continue
			}
			size, writeErr := writeIntentRecord(path, doc)
			if writeErr != nil {
				// 记录写不进去就一个字节都不删 —— 删不可逆，记录可重试。
				row.Error = "记录写入失败: " + writeErr.Error()
				_ = m.pg.SaveIntentRecord(ctx, row)
				log.Printf("[intent-converge] 记录写入失败 %s: %v", path, writeErr)
				processed++
				continue
			}
			if size <= 0 {
				row.Error = "记录文件为空，按失败处理"
				_ = m.pg.SaveIntentRecord(ctx, row)
				processed++
				continue
			}
			records++
			processed++
			row.SearchText = recordSearchText(doc)

			if mode == cleanupModeDelete {
				if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
					if workspaceHeldOpen(dir) {
						row.Error = "仍有进程的工作目录在这里，本轮跳过删除"
					} else {
						sz, _, rmErr := removePathKeepingData(dir)
						if rmErr != nil {
							row.Error = "删除失败: " + rmErr.Error()
						} else {
							row.Deleted = true
							row.FreedBytes = sz
							freed += sz
						}
					}
				}
			}
			if saveErr := m.pg.SaveIntentRecord(ctx, row); saveErr != nil {
				log.Printf("[intent-converge] 索引写入失败 task=%d intent=%d: %v", c.taskID, c.intentID, saveErr)
			}
		}
		if processed == 0 {
			break // 一条都推进不了，别原地打转
		}
	}
	return records, skipped, freed, nil
}

// ── 任务根目录（planner 工作区）收敛 ───────────────────────────────────────
//
// 意图收敛只管 tasks/<task>/i<intent>。planner 自己在任务根目录摊开的东西
// （osint 语料、源码审计目录之类）不在任何一条清理链路里：自动清理按意图
// 定位，快速清理只扫意图目录。生产上这块攒了 2 GB 以上，只增不减。
//
// 前置条件三条，缺一不做：
//   - 任务下至少有一个意图，且没有 open/running 的；
//   - 每个意图都已经有记录行（含「工作区已不存在」那种）；
//   - 这个任务还没有根目录记录行。
//
// 删除只针对「非意图目录」的直接子项。意图目录归上一段管，整片删任务根会把
// 还没收敛的意图工作区一起带走。

func isIntentDirName(name string) bool {
	return len(name) > 1 && name[0] == 'i' && isAllDigits(name[1:])
}

func taskRootRecordPath(dataDir string, taskID int64) string {
	return filepath.Join(recordRoot(dataDir), strconv.FormatInt(taskID, 10), "_task_root.json.gz")
}

// loadTaskRootCandidates 选出「意图全部收工且都已记录」的任务。
func (m *Manager) loadTaskRootCandidates(ctx context.Context, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := m.pg.QueryContext(ctx, `
		SELECT t.id
		FROM tasks t
		WHERE t.deleted_at IS NULL
		  AND EXISTS (SELECT 1 FROM exploration_nodes n
		              WHERE n.exploration_id = t.exploration_id AND n.kind = 'intent')
		  AND NOT EXISTS (SELECT 1 FROM exploration_nodes n
		                  WHERE n.exploration_id = t.exploration_id AND n.kind = 'intent'
		                    AND n.state IN ('open','running'))
		  AND NOT EXISTS (SELECT 1 FROM exploration_nodes n
		                  WHERE n.exploration_id = t.exploration_id AND n.kind = 'intent'
		                    AND NOT EXISTS (SELECT 1 FROM intent_records r
		                                    WHERE r.task_id = t.id AND r.intent_id = n.id))
		  AND NOT EXISTS (SELECT 1 FROM intent_records r
		                  WHERE r.task_id = t.id AND r.intent_id = 0)
		ORDER BY t.id
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// plannerEntries 返回任务根目录下不属于意图的直接子项。
func plannerEntries(taskDir string) ([]string, error) {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if isIntentDirName(e.Name()) {
			continue
		}
		out = append(out, filepath.Join(taskDir, e.Name()))
	}
	return out, nil
}

func (m *Manager) buildTaskRootRecord(taskID int64, taskDir string, entries []string) (intentRecordDoc, error) {
	doc := intentRecordDoc{
		Version:     recordSchemaVersion,
		Kind:        recordKindTaskRoot,
		TaskID:      taskID,
		State:       "task_root",
		Summary:     "任务根目录下的 planner 工作区",
		CompletedAt: time.Now(),
		GeneratedAt: time.Now(),
	}
	for _, p := range entries {
		info, err := os.Lstat(p)
		if err != nil {
			continue
		}
		name := filepath.Base(p)
		if !info.IsDir() {
			doc.Totals.Files++
			doc.Totals.Bytes += info.Size()
			if f, ok := describeRecordFile(p, name); ok {
				doc.Files = append(doc.Files, f)
			}
			continue
		}
		files := countFiles(p)
		size := pathSize(p)
		doc.Totals.Files += files
		doc.Totals.Bytes += size
		if cat := derivedCategory(name); cat != "" {
			// 派生目录本来就要删，逐文件登记是噪音。
			doc.Derived = append(doc.Derived, recordDerived{
				Path: name, Category: cat, Size: size, Files: files,
			})
			doc.Totals.Derived += size
			continue
		}
		collectRecordFiles(taskDir, p, &doc)
	}
	return doc, nil
}

// convergeTaskRootsOnce 记录并（按模式）删除已完成任务的 planner 工作区。
func (m *Manager) convergeTaskRootsOnce(ctx context.Context, limit int) (records int, freed int64, err error) {
	if m == nil || m.pg == nil || m.dir == "" {
		return 0, 0, nil
	}
	mode := m.cleanupMode()
	cands, loadErr := m.loadTaskRootCandidates(ctx, limit)
	if loadErr != nil {
		return 0, 0, loadErr
	}
	for _, taskID := range cands {
		taskDir := filepath.Join(m.dir, "tasks", strconv.FormatInt(taskID, 10))
		if info, statErr := os.Stat(taskDir); statErr != nil || !info.IsDir() {
			_ = m.pg.SaveIntentRecord(ctx, db.IntentRecord{
				TaskID: taskID, IntentID: 0, Kind: recordKindTaskRoot,
				State: "task_root", Missing: true, Error: "任务目录不存在，已跳过",
			})
			continue
		}
		entries, readErr := plannerEntries(taskDir)
		if readErr != nil {
			continue
		}
		if len(entries) == 0 {
			// 只剩意图目录，没有 planner 摊开的东西。记一行断掉重试。
			if saveErr := m.pg.SaveIntentRecord(ctx, db.IntentRecord{
				TaskID: taskID, IntentID: 0, Kind: recordKindTaskRoot,
				State: "task_root", Summary: "任务根目录没有 planner 工作区",
			}); saveErr != nil {
				return records, freed, saveErr
			}
			continue
		}

		doc, buildErr := m.buildTaskRootRecord(taskID, taskDir, entries)
		path := taskRootRecordPath(m.dir, taskID)
		row := db.IntentRecord{
			TaskID: taskID, IntentID: 0, Kind: recordKindTaskRoot, State: "task_root",
			Summary: doc.Summary, RecordPath: path,
			FileCount: doc.Totals.Files, TotalBytes: doc.Totals.Bytes,
		}
		if buildErr != nil {
			row.Error = buildErr.Error()
			_ = m.pg.SaveIntentRecord(ctx, row)
			continue
		}
		size, writeErr := writeIntentRecord(path, doc)
		if writeErr != nil || size <= 0 {
			row.Error = "记录写入失败"
			if writeErr != nil {
				row.Error += ": " + writeErr.Error()
			}
			// 记录没落盘就不删，和意图收敛同一条规矩。
			_ = m.pg.SaveIntentRecord(ctx, row)
			continue
		}
		records++
		row.SearchText = recordSearchText(doc)

		if mode == cleanupModeDelete {
			var planned int64
			for _, p := range entries {
				planned += pathSize(p)
			}
			if workspaceHeldOpen(taskDir) {
				row.Error = "仍有进程的工作目录在这里，本轮跳过删除"
			} else {
				ok := true
				for _, p := range entries {
					if _, _, rmErr := removePathKeepingData(p); rmErr != nil {
						ok = false
						row.Error = "部分删除失败: " + rmErr.Error()
					}
				}
				if ok {
					row.Deleted = true
					row.FreedBytes = planned
					freed += planned
				}
			}
		}
		if saveErr := m.pg.SaveIntentRecord(ctx, row); saveErr != nil {
			log.Printf("[intent-converge] 任务工作区索引写入失败 task=%d: %v", taskID, saveErr)
		}
	}
	return records, freed, nil
}

// purgeRecordedWorkspaces 补删「已经在 record 模式下留过记录、但工作区还没删」的老目录。
//
// 用户从 record 切到 delete 后，loadConvergeCandidates 的 NOT EXISTS 会跳过已有记录行，
// 导致切换前攒下来的几千个已记录工作区永远躺在盘上。这里只在 mode=delete 时跑，
// 逐个校验记录文件存在且非空，再按意图/任务根两种口径做删除并把 deleted=true 写回索引。
func (m *Manager) purgeRecordedWorkspaces(ctx context.Context, limit int) (deleted int, freed int64, err error) {
	if m == nil || m.pg == nil || m.dir == "" || m.cleanupMode() != cleanupModeDelete {
		return 0, 0, nil
	}
	if limit <= 0 {
		limit = convergeBatchLimit
	}
	// 用 cursor(id > afterID) 翻页，避免遇到「被进程占用而跳过」的行时反复卡在同一批。
	var afterID int64
	for pass := 0; pass < 64 && deleted < limit; pass++ {
		rows, qErr := m.pg.QueryContext(ctx, `
			SELECT r.id, r.task_id, r.intent_id, COALESCE(NULLIF(r.kind,''), 'intent'), r.record_path
			FROM intent_records r
			JOIN tasks t ON t.id = r.task_id
			LEFT JOIN exploration_nodes n
			  ON r.intent_id > 0 AND n.id = r.intent_id AND n.exploration_id = t.exploration_id
			WHERE t.deleted_at IS NULL
			  AND r.id > $1
			  AND r.deleted = false
			  AND r.missing = false
			  AND r.record_path <> ''
			  AND (
			      (r.intent_id > 0 AND n.kind = 'intent' AND n.state IN ('done','blocked','exhausted','stopped'))
			      OR (r.intent_id = 0 AND r.kind = 'task_root'
			          AND NOT EXISTS (SELECT 1 FROM exploration_nodes a
			                          WHERE a.exploration_id = t.exploration_id AND a.kind = 'intent'
			                            AND a.state IN ('open','running')))
			  )
			ORDER BY r.id
			LIMIT $2`, afterID, convergeBatchLimit)
		if qErr != nil {
			return deleted, freed, qErr
		}
		type item struct {
			id         int64
			taskID     int64
			intentID   int64
			kind       string
			recordPath string
		}
		var batch []item
		for rows.Next() {
			var it item
			if scanErr := rows.Scan(&it.id, &it.taskID, &it.intentID, &it.kind, &it.recordPath); scanErr != nil {
				continue
			}
			batch = append(batch, it)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return deleted, freed, rowsErr
		}
		if len(batch) == 0 {
			break
		}
		for _, it := range batch {
			afterID = it.id
			if deleted >= limit {
				break
			}
			// 记录文件必须真实存在且非空，否则不动工作区。
			recInfo, recErr := os.Stat(it.recordPath)
			if recErr != nil || recInfo.IsDir() || recInfo.Size() <= 0 {
				_ = m.pg.SetIntentRecordError(ctx, it.id, "记录文件缺失或为空，跳过补删")
				continue
			}
			if it.kind == recordKindTaskRoot && it.intentID == 0 {
				taskDir := filepath.Join(m.dir, "tasks", strconv.FormatInt(it.taskID, 10))
				if info, statErr := os.Stat(taskDir); statErr != nil || !info.IsDir() {
					_ = m.pg.MarkIntentRecordDeleted(ctx, it.id, 0)
					deleted++
					continue
				}
				entries, readErr := plannerEntries(taskDir)
				if readErr != nil {
					continue
				}
				if len(entries) == 0 {
					_ = m.pg.MarkIntentRecordDeleted(ctx, it.id, 0)
					deleted++
					continue
				}
				if workspaceHeldOpen(taskDir) {
					_ = m.pg.SetIntentRecordError(ctx, it.id, "仍有进程的工作目录在这里，本轮跳过补删")
					continue
				}
				var planned int64
				for _, p := range entries {
					planned += pathSize(p)
				}
				ok := true
				for _, p := range entries {
					if _, _, rmErr := removePathKeepingData(p); rmErr != nil {
						ok = false
						_ = m.pg.SetIntentRecordError(ctx, it.id, "补删失败: "+rmErr.Error())
					}
				}
				if ok {
					_ = m.pg.MarkIntentRecordDeleted(ctx, it.id, planned)
					freed += planned
					deleted++
				}
				continue
			}

			dir := filepath.Join(m.dir, "tasks", strconv.FormatInt(it.taskID, 10),
				"i"+strconv.FormatInt(it.intentID, 10))
			info, statErr := os.Stat(dir)
			if statErr != nil || !info.IsDir() {
				// 工作区已不在盘上（比如手动抢救删过），把索引状态对齐成 deleted=true。
				_ = m.pg.MarkIntentRecordDeleted(ctx, it.id, 0)
				deleted++
				continue
			}
			if workspaceHeldOpen(dir) {
				_ = m.pg.SetIntentRecordError(ctx, it.id, "仍有进程的工作目录在这里，本轮跳过补删")
				continue
			}
			sz, _, rmErr := removePathKeepingData(dir)
			if rmErr != nil {
				_ = m.pg.SetIntentRecordError(ctx, it.id, "补删失败: "+rmErr.Error())
				continue
			}
			_ = m.pg.MarkIntentRecordDeleted(ctx, it.id, sz)
			freed += sz
			deleted++
		}
	}
	return deleted, freed, nil
}

// startIntentConvergence 启动即跑一轮，之后随例行清理同一个节奏。
func (m *Manager) startIntentConvergence() {
	if m == nil || m.pg == nil || m.dir == "" {
		return
	}
	run := func(maxRecords int) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		n, skipped, freed, err := m.convergeOnce(ctx, maxRecords)
		if err != nil {
			log.Printf("[intent-converge] 本轮失败: %v", err)
			return
		}
		if n > 0 || skipped > 0 {
			log.Printf("[intent-converge] 收敛 %d 个、跳过 %d 个空工作区，释放 %.1f MB（模式 %s）",
				n, skipped, float64(freed)/1048576, m.cleanupMode())
		}
		// 意图全部收工的任务，根目录下的 planner 工作区也一并收敛。
		tr, tfreed, terr := m.convergeTaskRootsOnce(ctx, convergeTaskRootBatch)
		if terr != nil {
			log.Printf("[intent-converge] 任务工作区收敛失败: %v", terr)
		} else if tr > 0 {
			log.Printf("[intent-converge] 任务工作区收敛 %d 个，释放 %.1f MB（模式 %s）",
				tr, float64(tfreed)/1048576, m.cleanupMode())
		}
		// 切到 delete 模式后，把之前在 record 模式下留过记录的老工作区一并补删。
		if pd, pfreed, perr := m.purgeRecordedWorkspaces(ctx, maxRecords); perr != nil {
			log.Printf("[intent-converge] 补删已记录工作区失败: %v", perr)
		} else if pd > 0 {
			log.Printf("[intent-converge] 补删 %d 个已记录工作区，释放 %.1f MB",
				pd, float64(pfreed)/1048576)
		}
		m.pruneIntentRecords(ctx)
	}
	// 启动时给一个大额度：存量回填（工作区早没了的意图）只花一次 stat 加一条插入，
	// 一轮就能清完；真正生成记录的仍然受 maxRecords 限制。
	run(5000)
	go func() {
		t := time.NewTicker(workspaceRetentionInterval)
		defer t.Stop()
		for range t.C {
			run(convergeBatchLimit)
		}
	}()
}

// pruneIntentRecords 按保留天数清理过期的记录文件与索引。
func (m *Manager) pruneIntentRecords(ctx context.Context) {
	days := m.recordRetentionDays()
	if days <= 0 {
		return
	}
	paths, err := m.pg.PruneIntentRecords(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		log.Printf("[intent-converge] 清理过期记录失败: %v", err)
		return
	}
	for _, p := range paths {
		if strings.HasPrefix(p, recordRoot(m.dir)) {
			_ = os.Remove(p)
		}
	}
}

// ── HTTP ──────────────────────────────────────────────────────────────────────

func (s *Server) storageListRecords(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库未就绪")
		return
	}
	taskID, _ := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.m.pg.ListIntentRecords(r.Context(), taskID, limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"records": items})
}

func (s *Server) storageRecordContent(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库未就绪")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rec, err := s.m.pg.GetIntentRecord(r.Context(), id)
	if err != nil || rec == nil {
		writeErr(w, 404, "记录不存在")
		return
	}
	fh, err := os.Open(rec.RecordPath)
	if err != nil {
		writeErr(w, 404, "记录文件不存在: "+err.Error())
		return
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		writeErr(w, 500, "记录文件损坏: "+err.Error())
		return
	}
	defer gz.Close()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.Copy(w, gz)
}

// storageConverge 手动触发一轮收敛（后台跑，立刻返回）。
func (s *Server) storageConverge(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库未就绪")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if n, skipped, freed, err := s.m.convergeOnce(ctx, 5000); err != nil {
			log.Printf("[intent-converge] 手动触发失败: %v", err)
		} else {
			log.Printf("[intent-converge] 手动触发：收敛 %d 个、跳过 %d 个，释放 %.1f MB",
				n, skipped, float64(freed)/1048576)
		}
		if tr, tfreed, terr := s.m.convergeTaskRootsOnce(ctx, 200); terr != nil {
			log.Printf("[intent-converge] 手动触发任务工作区失败: %v", terr)
		} else if tr > 0 {
			log.Printf("[intent-converge] 手动触发任务工作区：%d 个，释放 %.1f MB",
				tr, float64(tfreed)/1048576)
		}
		if pd, pfreed, perr := s.m.purgeRecordedWorkspaces(ctx, 5000); perr != nil {
			log.Printf("[intent-converge] 手动补删已记录工作区失败: %v", perr)
		} else if pd > 0 {
			log.Printf("[intent-converge] 手动补删已记录工作区：%d 个，释放 %.1f MB",
				pd, float64(pfreed)/1048576)
		}
	}()
	writeJSON(w, 202, map[string]any{"started": true, "mode": s.m.cleanupMode()})
}
