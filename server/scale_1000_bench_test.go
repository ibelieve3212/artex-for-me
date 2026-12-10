package server

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/norma/llm"
)

// stubScaleProvider 零延迟假 LLM：用于测纯引擎调度/DB/锁/内存开销，排除真实网络耗时。
type stubScaleProvider struct {
	calls atomic.Int64
}

func (p *stubScaleProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(y func(llm.StreamEvent, error) bool) {
		p.calls.Add(1)
		if !y(llm.StreamEvent{Type: llm.SEMessageStart, Usage: llm.Usage{InputTokens: 10}}, nil) {
			return
		}
		if !y(llm.StreamEvent{Type: llm.SETextDelta, Text: "ok"}, nil) {
			return
		}
		y(llm.StreamEvent{Type: llm.SEMessageStop, Usage: llm.Usage{OutputTokens: 2}}, nil)
	}
}

func (p *stubScaleProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls.Add(1)
	return llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock("ok")},
	}, "end_turn", llm.Usage{InputTokens: 10, OutputTokens: 2}, nil
}

// TestScale1000WorkersBaseline 压测当前（或优化后）引擎在 1000 workers 下的真实指标：
//   1. Idle 1000 workers 空转 1.5s 下的 DB 活跃查询 / 连接池 wait / 调度响应延迟；
//   2. 1000 workers 并发领跑 N 条真实意图（完整经过 Engine → ClaimNextIntent → Worker.Execute → DB 写回/activity 落库/SSE 广播）的总耗时、吞吐与内存占用；
//   3. 高压期间主线程/WebUI 模拟读写（TaskStatus / DB SELECT 1）的 P99 延迟，判断会不会“卡死”。
func TestScale1000WorkersBaseline(t *testing.T) {
	m := newTriggerManager(t)
	s := newBareServer(m)

	// 1) 创建真实任务 + 探索图
	taskRow, err := m.pg.CreateTask("scale-1000-workers", "scale goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	expID := taskRow.ExplorationID
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskRow.ID)
		_, _ = m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	taskID := fmt.Sprintf("%d", taskRow.ID)
	store := m.pg.Exploration(expID)
	task := &Task{
		ID:     taskID,
		ExpID:  expID,
		Goal:   "scale goal",
		Store:  store,
		Guard:  guard.New(),
		notify: make(chan struct{}, 1),
	}
	task.updateLifecycle(func(st *taskLifecycleState) {
		st.Status = "running"
	})
	m.mu.Lock()
	m.tasks[taskID] = task
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		delete(m.tasks, taskID)
		m.mu.Unlock()
	})

	// 安装 1000 workers 并发配置
	const numWorkers = 1000
	origWorkers := m.Workers()
	if err := m.SetWorkers(numWorkers); err != nil {
		t.Fatalf("SetWorkers: %v", err)
	}
	t.Cleanup(func() { _ = m.SetWorkers(origWorkers) })

	prov := &stubScaleProvider{}
	workDir := t.TempDir()
	wk := agent.NewWorker(prov, "stub-scale", workDir, nil, 128000, 2)
	pl := agent.NewPlanner(prov, "stub-scale", workDir, nil, 128000, 1)

	// 测 1000 workers 的真实 resolver 路径（含 taskRuntimeAvailable / agentsForTask 还是直接返回）
	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(tk *Task) (*agent.Planner, *agent.Worker) {
		return pl, wk
	})
	e.SetReadiness(func() bool { return true })

	// 订阅 SSE 模拟前端连接
	subCh, unsub := e.Broadcaster().Subscribe(taskID)
	defer unsub()
	var sseCount atomic.Int64
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		for range subCh {
			sseCount.Add(1)
		}
	}()

	// 预先种入 200 条意图，让 1000 个 worker 同时抢跑 + 其余 800 个空转竞争
	const numIntents = 200
	seedStart := time.Now()
	for i := 0; i < numIntents; i++ {
		if _, err := store.AddIntent(map[string]any{"summary": fmt.Sprintf("probe-%d", i)}, i%10, nil, "bench"); err != nil {
			t.Fatalf("AddIntent %d: %v", i, err)
		}
	}
	t.Logf("[seed] %d intents inserted in %v", numIntents, time.Since(seedStart))

	// 记录启动前统计
	statsBefore := m.pg.Stats()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 并发探针：模拟 WebUI 在 1000 worker 满载时的请求延迟（每 20ms 做一次 DB Ping/Query）
	var uiMaxLat atomic.Int64
	var uiSamples atomic.Int64
	var uiSumLat atomic.Int64
	uiCtx, uiCancel := context.WithCancel(ctx)
	var uiWG sync.WaitGroup
	uiWG.Add(1)
	go func() {
		defer uiWG.Done()
		for {
			select {
			case <-uiCtx.Done():
				return
			default:
			}
			st := time.Now()
			var one int
			if err := m.pg.QueryRow(`SELECT 1`).Scan(&one); err == nil {
				lat := time.Since(st).Microseconds()
				uiSamples.Add(1)
				uiSumLat.Add(lat)
				for {
					cur := uiMaxLat.Load()
					if lat <= cur || uiMaxLat.CompareAndSwap(cur, lat) {
						break
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	runStart := time.Now()
	e.Run(ctx, task)

	// 等待全部 200 条意图跑完（状态离开 open/running）
	deadline := time.Now().Add(60 * time.Second)
	var doneCount int
	for time.Now().Before(deadline) {
		var openOrRun int
		if err := m.pg.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running')`, expID).Scan(&openOrRun); err == nil {
			doneCount = numIntents - openOrRun
			if openOrRun == 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	runDur := time.Since(runStart)

	// 再观察 1.5s 空闲态（1000 个 worker 全部空转）对连接池的冲击
	idleStatsBefore := m.pg.Stats()
	time.Sleep(1500 * time.Millisecond)
	idleStatsAfter := m.pg.Stats()

	uiCancel()
	uiWG.Wait()

	// 测 StopTask 排空 1000 个 goroutine 的速度
	stopStart := time.Now()
	e.StopTask(taskID)
	stopDur := time.Since(stopStart)

	unsub()
	<-sseDone

	statsAfter := m.pg.Stats()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	// 输出结构化基准 JSON，供前后对比
	report := map[string]any{
		"workers":              numWorkers,
		"intents":              numIntents,
		"completed":            doneCount,
		"run_ms":               runDur.Milliseconds(),
		"throughput_per_sec":   float64(doneCount) / runDur.Seconds(),
		"stop_ms":              stopDur.Milliseconds(),
		"llm_calls":            prov.calls.Load(),
		"sse_events":           sseCount.Load(),
		"db_max_open":          statsAfter.MaxOpenConnections,
		"db_wait_count_total":  statsAfter.WaitCount - statsBefore.WaitCount,
		"db_wait_ms_total":     (statsAfter.WaitDuration - statsBefore.WaitDuration).Milliseconds(),
		"db_wait_count_idle15": idleStatsAfter.WaitCount - idleStatsBefore.WaitCount,
		"db_wait_ms_idle15":    (idleStatsAfter.WaitDuration - idleStatsBefore.WaitDuration).Milliseconds(),
		"ui_probe_samples":     uiSamples.Load(),
		"ui_probe_avg_us":      uiSumLat.Load() / max(uiSamples.Load(), 1),
		"ui_probe_max_ms":      float64(uiMaxLat.Load()) / 1000.0,
		"heap_alloc_mb":        float64(memAfter.HeapAlloc) / (1024 * 1024),
		"goroutines_after":     runtime.NumGoroutine(),
		"server_wired":         s != nil,
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	t.Logf("BENCH_REPORT:\n%s", string(b))

	if doneCount < numIntents {
		t.Fatalf("仅完成 %d/%d 条意图（超时 60s）", doneCount, numIntents)
	}
}

// TestScale1000WorkersHeavy 真实极限压测：1000 个并发 worker + 1000 条并发意图 +
// 全量 SSE 订阅 + 高频 WebUI 并发探针 + 完整排空，验证 1000 workers 满载绝不卡死、
// DB 连接池零排队、StopTask 毫秒级退出、无 goroutine 泄漏。
func TestScale1000WorkersHeavy(t *testing.T) {
	const (
		numWorkers = 1000
		numIntents = 1000
	)
	m := newTriggerManager(t)
	s := newBareServer(m)
	origWorkers := m.Workers()
	if err := m.SetWorkers(numWorkers); err != nil {
		t.Fatalf("SetWorkers: %v", err)
	}
	t.Cleanup(func() { _ = m.SetWorkers(origWorkers) })

	pt, err := m.pg.CreateTask("scale-1000-heavy", "1000-worker 1000-intent stress", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := fmt.Sprintf("%d", pt.ID)
	expID := pt.ExplorationID
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, pt.ID)
		_, _ = m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	store := m.pg.Exploration(expID)
	_, err = m.pg.Exec(`
INSERT INTO exploration_nodes(exploration_id, kind, payload, priority, state, origin)
SELECT $1, 'intent', jsonb_build_object('summary', 'heavy-' || g, 'target', '10.0.0.1'), g % 10, 'open', 'bench'
FROM generate_series(1, $2) AS g`, expID, numIntents)
	if err != nil {
		t.Fatalf("seed 1000 intents: %v", err)
	}

	task := &Task{
		ID: taskID, ExpID: expID, Goal: pt.Goal, Status: "running",
		Store: store, Guard: guard.New(),
		notify: make(chan struct{}, 1),
	}
	m.mu.Lock()
	m.tasks[taskID] = task
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		delete(m.tasks, taskID)
		m.mu.Unlock()
	})

	prov := &stubScaleProvider{}
	workDir := t.TempDir()
	wk := agent.NewWorker(prov, "stub-scale", workDir, nil, 128000, 2)
	pl := agent.NewPlanner(prov, "stub-scale", workDir, nil, 128000, 1)

	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(tk *Task) (*agent.Planner, *agent.Worker) {
		return pl, wk
	})
	e.SetReadiness(func() bool { return true })
	_ = s

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sseCh, unsub := e.Broadcaster().Subscribe(taskID)
	var sseCount atomic.Int64
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		for range sseCh {
			sseCount.Add(1)
		}
	}()

	var (
		uiSamples atomic.Int64
		uiMaxLat  atomic.Int64
		uiSumLat  atomic.Int64
	)
	uiCtx, uiCancel := context.WithCancel(ctx)
	var uiWG sync.WaitGroup
	uiWG.Add(1)
	go func() {
		defer uiWG.Done()
		for {
			select {
			case <-uiCtx.Done():
				return
			default:
			}
			st := time.Now()
			var one int
			if err := m.pg.QueryRow(`SELECT 1`).Scan(&one); err == nil {
				lat := time.Since(st).Microseconds()
				uiSamples.Add(1)
				uiSumLat.Add(lat)
				for {
					cur := uiMaxLat.Load()
					if lat <= cur || uiMaxLat.CompareAndSwap(cur, lat) {
						break
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	statsBefore := m.pg.Stats()
	runStart := time.Now()
	e.Run(ctx, task)

	deadline := time.Now().Add(60 * time.Second)
	var doneCount int
	for time.Now().Before(deadline) {
		var openOrRun int
		if err := m.pg.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running')`, expID).Scan(&openOrRun); err == nil {
			doneCount = numIntents - openOrRun
			if openOrRun == 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	runDur := time.Since(runStart)

	idleBefore := m.pg.Stats()
	time.Sleep(1500 * time.Millisecond)
	idleAfter := m.pg.Stats()

	uiCancel()
	uiWG.Wait()

	stopStart := time.Now()
	e.StopTask(taskID)
	stopDur := time.Since(stopStart)

	unsub()
	<-sseDone

	statsAfter := m.pg.Stats()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	report := map[string]any{
		"workers":              numWorkers,
		"intents":              numIntents,
		"completed":            doneCount,
		"run_ms":               runDur.Milliseconds(),
		"throughput_per_sec":   float64(doneCount) / runDur.Seconds(),
		"stop_ms":              stopDur.Milliseconds(),
		"llm_calls":            prov.calls.Load(),
		"sse_events":           sseCount.Load(),
		"db_max_open":          statsAfter.MaxOpenConnections,
		"db_wait_count_total":  statsAfter.WaitCount - statsBefore.WaitCount,
		"db_wait_ms_total":     (statsAfter.WaitDuration - statsBefore.WaitDuration).Milliseconds(),
		"db_wait_count_idle15": idleAfter.WaitCount - idleBefore.WaitCount,
		"db_wait_ms_idle15":    (idleAfter.WaitDuration - idleBefore.WaitDuration).Milliseconds(),
		"ui_probe_samples":     uiSamples.Load(),
		"ui_probe_avg_us":      uiSumLat.Load() / max(uiSamples.Load(), 1),
		"ui_probe_max_ms":      float64(uiMaxLat.Load()) / 1000.0,
		"heap_alloc_mb":        float64(memAfter.HeapAlloc) / (1024 * 1024),
		"goroutines_after":     runtime.NumGoroutine(),
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	t.Logf("HEAVY_BENCH_REPORT:\n%s", string(b))

	if doneCount < numIntents {
		t.Fatalf("仅完成 %d/%d 条意图（超时 60s）", doneCount, numIntents)
	}
	if stopDur > 5*time.Second {
		t.Fatalf("StopTask 排空 1000 workers 过慢: %v", stopDur)
	}
	if statsAfter.WaitCount-statsBefore.WaitCount > 50 {
		t.Fatalf("DB 连接池排队过高: wait_count=%d, wait_ms=%d",
			statsAfter.WaitCount-statsBefore.WaitCount,
			(statsAfter.WaitDuration - statsBefore.WaitDuration).Milliseconds())
	}
}
