package agent

import (
	"encoding/json"
	"sync"
	"time"
)

// workerOverviewCache 在单进程内按 explorationID 缓存最近一次计算好的 worker 态势
// 块（JSON 序列化后的启动 user 消息文本），TTL=2s。
//
// 为什么必须加这层：当 1000 个 worker 同时领到意图开跑时，若每个 worker 各自调
// graphOverviewData()，单是拉态势就会发出 1000 × 12 = 12,000 条大表查询（其中
// Edges(5000) / ListByKind(1000) × 2 + loadColdGraph 极其沉重），瞬间把 DB 连接池
// 打死。而 worker 的全局态势块本身注释就写明了「可降级、容忍 stale，只用于大局
// 感知」，planner 依然每次实时算、绝不走这个缓存。
//
// 使用 singleflight 语义（per-exploration entry mutex + 2s TTL）：同一时刻 1000 个
// worker 同时进场时，只有第 1 个打 DB，其余 999 个直接复用结果（0 DB 往返、0 重复
// JSON marshal）。
const workerOverviewCacheTTL = 2 * time.Second

// cachedWorkerOverview 返回探索图的 worker 态势文本（2s TTL）。
// 热路径只拿 RLock 读已缓存文本，完全无锁竞争；仅当冷启动或过期时用每 expID 独立
// singleflight 合并回源（1000 个 worker 同时进场只查 1 次 DB）。
type workerOverviewEntry struct {
	mu      sync.RWMutex
	text    string
	exp     time.Time
	sfMu    sync.Mutex
	loading chan struct{}
}

var workerOverviewCache sync.Map // expID (int64) -> *workerOverviewEntry

func cachedWorkerOverview(expID int64, compute func() map[string]any) string {
	if expID <= 0 {
		return renderWorkerGraphOverview(compute())
	}
	v, _ := workerOverviewCache.LoadOrStore(expID, &workerOverviewEntry{})
	entry := v.(*workerOverviewEntry)

	now := time.Now()
	entry.mu.RLock()
	if now.Before(entry.exp) && entry.text != "" {
		text := entry.text
		entry.mu.RUnlock()
		return text
	}
	entry.mu.RUnlock()

	entry.sfMu.Lock()
	// double-check
	entry.mu.RLock()
	if time.Now().Before(entry.exp) && entry.text != "" {
		text := entry.text
		entry.mu.RUnlock()
		entry.sfMu.Unlock()
		return text
	}
	entry.mu.RUnlock()
	if entry.loading != nil {
		waitCh := entry.loading
		entry.sfMu.Unlock()
		<-waitCh
		entry.mu.RLock()
		text := entry.text
		entry.mu.RUnlock()
		return text
	}
	ch := make(chan struct{})
	entry.loading = ch
	entry.sfMu.Unlock()

	text := renderWorkerGraphOverview(compute())

	entry.mu.Lock()
	entry.text = text
	entry.exp = time.Now().Add(workerOverviewCacheTTL)
	entry.mu.Unlock()

	entry.sfMu.Lock()
	entry.loading = nil
	entry.sfMu.Unlock()
	close(ch)
	return text
}

// InvalidateWorkerOverviewCache 清除指定探索图的 worker 态势缓存（0 = 清全部）。
func InvalidateWorkerOverviewCache(expID int64) {
	if expID <= 0 {
		workerOverviewCache.Range(func(k, _ any) bool {
			workerOverviewCache.Delete(k)
			return true
		})
		return
	}
	workerOverviewCache.Delete(expID)
}

// renderWorkerGraphOverviewJSON 保留仅供内部诊断/基准对比。
func renderWorkerGraphOverviewJSON(data map[string]any) string {
	delete(data, "coverage")
	b, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	return string(b)
}
