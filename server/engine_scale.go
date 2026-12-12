package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ===========================================================================
// 高并发扩展层：
//   1. taskActivityWriter —— 按任务合并并发写入 activity 的批处理器；
//   2. taskDispatcher     —— 单任务统一批量领取器（消灭 N worker 轮询惊群）。
//
// 当一个任务开 1000 个 worker 时：
//   · 老路径：1000 个 goroutine 各自轮询 ClaimNextIntent（800ms~5s）+ 每条活动单发
//     INSERT，连接池（32~48）瞬间打满，UI 请求被排队阻塞数百毫秒甚至数秒。
//   · 新路径：
//     - 一个任务无论 3 个还是 1000 个 worker，只有 1 个 dispatcher 负责从 DB 批量
//       ClaimNextIntentsBatch(limit=空闲数)，派发给通过 channel 阻塞等待的 worker。
//       空闲态 1000 个 worker 彻底零 DB 查询（仅 1 个 dispatcher 退避轮询，空闲开销
//       降 1000×）。
//     - 并发 emitActivity 在微秒级窗口内合批为单条多值 INSERT ... RETURNING id，
//       单条到达时零额外等待直接刷库，突发并发时自动凑批（最多 64 条 / 最多 8ms），
//       写入成功立刻把真实的 id + CreatedAt 广播给 SSE 并返回给调用方，语义与原
//       同步写入 100% 一致。
// ===========================================================================

const (
	actBatchMaxSize  = 256
	actBatchMaxWait  = 4 * time.Millisecond
	actQueueCapacity = 32768

	// dispatcher 单次批量领取上限：每次最多一次 SQL 拉 256 条意图，让 1000+ 个
	// worker 在 4 次 DB 往返内就全部满载起飞。
	dispatchClaimBatchMax = 256

	stateBatchMaxSize  = 256
	stateBatchMaxWait  = 4 * time.Millisecond
	stateQueueCapacity = 32768
)

// errDatabaseClosedText 是 database/sql 在连接池被 Close() 后返回的错误文案。
// 该错误值（errDBClosed）在标准库里是未导出的（Go 1.27.4 仍如此），没有
// errors.Is 可用的导出哨兵，只能按文案比对。
//
// 安全性：这句话只由 sql.DB.Close() 产生，不会由瞬时故障（连接重置、池等满、
// 上下文超时）产生 —— 所以拿它当「进程级终态」判据不会误杀可重试的故障。
const errDatabaseClosedText = "sql: database is closed"

// isDBClosedErr 判断错误是否意味着连接池已被永久关闭。
func isDBClosedErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), errDatabaseClosedText)
}

type activityWriteReq struct {
	act  db.Activity
	done chan activityWriteRes
}

type activityWriteRes struct {
	id  int64
	err error
}

type taskActivityWriter struct {
	e    *Engine
	task *Task
	ch   chan activityWriteReq
	stop chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

func (e *Engine) activityWriterFor(t *Task) *taskActivityWriter {
	if v, ok := e.actWriters.Load(t.ID); ok {
		return v.(*taskActivityWriter)
	}
	w := &taskActivityWriter{
		e:    e,
		task: t,
		ch:   make(chan activityWriteReq, actQueueCapacity),
		stop: make(chan struct{}),
	}
	actual, loaded := e.actWriters.LoadOrStore(t.ID, w)
	if loaded {
		return actual.(*taskActivityWriter)
	}
	w.wg.Add(1)
	go w.loop()
	return w
}

func (e *Engine) stopActivityWriter(taskID string) {
	if v, ok := e.actWriters.LoadAndDelete(taskID); ok {
		v.(*taskActivityWriter).Close()
	}
}

func (w *taskActivityWriter) Close() {
	w.once.Do(func() {
		close(w.stop)
		w.wg.Wait()
	})
}

// Write 入队并同步等待落库结果，语义与直接调 appendActivity 完全等价。
func (w *taskActivityWriter) Write(r db.Activity) (int64, error) {
	req := activityWriteReq{
		act:  r,
		done: make(chan activityWriteRes, 1),
	}
	select {
	case w.ch <- req:
	case <-w.stop:
		// 已关闭时退回直写，避免丢失收尾活动
		return w.e.appendActivityDirect(w.task, r)
	}
	res := <-req.done
	return res.id, res.err
}

func (w *taskActivityWriter) loop() {
	defer w.wg.Done()
	batch := make([]activityWriteReq, 0, actBatchMaxSize)
	timer := time.NewTimer(actBatchMaxWait)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		if len(batch) == 1 {
			id, err := w.e.appendActivityDirect(w.task, batch[0].act)
			batch[0].done <- activityWriteRes{id: id, err: err}
			batch = batch[:0]
			return
		}
		items := make([]db.Activity, len(batch))
		for i := range batch {
			items[i] = batch[i].act
		}
		ids, err := w.task.Store.AppendActivitiesBatch(items)
		if err == nil && len(ids) == len(batch) {
			for i := range batch {
				batch[i].done <- activityWriteRes{id: ids[i]}
			}
			batch = batch[:0]
			return
		}
		// 批写偶发失败（如某条 FK/约束问题）：降级逐条写入，保证其余正常记录不连坐
		for i := range batch {
			id, e1 := w.e.appendActivityDirect(w.task, batch[i].act)
			batch[i].done <- activityWriteRes{id: id, err: e1}
		}
		batch = batch[:0]
	}

	for {
		select {
		case <-w.stop:
			// 排空队列中残余请求再退出
			for {
				select {
				case req := <-w.ch:
					batch = append(batch, req)
					if len(batch) >= actBatchMaxSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		case req := <-w.ch:
			batch = append(batch, req)
			// 非阻塞贪婪吸纳已就绪的并发写请求，凑成一批
		drainNow:
			for len(batch) < actBatchMaxSize {
				select {
				case more := <-w.ch:
					batch = append(batch, more)
				default:
					break drainNow
				}
			}
			// 若只收到 1 条且队列空，短暂等待 actBatchMaxWait 看是否有并发批次汇入；
			// 若队列里还有积压（说明正处高并发），已经凑够立刻刷，绝不多等。
			if len(batch) < actBatchMaxSize {
				resetPlannerTimer(timer, actBatchMaxWait)
			waitMore:
				for len(batch) < actBatchMaxSize {
					select {
					case more := <-w.ch:
						batch = append(batch, more)
					case <-timer.C:
						break waitMore
					case <-w.stop:
						flush()
						return
					}
				}
			}
			flush()
		}
	}
}

// ---------------------------------------------------------------------------
// taskDispatcher：单任务意图批派发器
// ---------------------------------------------------------------------------

type dispatchedIntent struct {
	node *db.Node
}

type taskDispatcher struct {
	e         *Engine
	task      *Task
	workers   int
	workCh    chan dispatchedIntent
	wakeCh    chan struct{}
	done      chan struct{} // Run 退出时关闭，供测试/诊断观测派发器是否还活着
	idleCount atomic.Int64  // 当前阻塞等待领活的空闲 worker 数
}

func newTaskDispatcher(e *Engine, t *Task, workers int) *taskDispatcher {
	capSz := workers
	if capSz < 16 {
		capSz = 16
	}
	if capSz > 2048 {
		capSz = 2048
	}
	return &taskDispatcher{
		e:       e,
		task:    t,
		workers: workers,
		workCh:  make(chan dispatchedIntent, capSz),
		wakeCh:  make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
}

// dispatcherDone 返回任务派发器的退出信号（nil = 该任务没有注册派发器）。
func (e *Engine) dispatcherDone(taskID string) <-chan struct{} {
	if v, ok := e.dispatchers.Load(taskID); ok {
		return v.(*taskDispatcher).done
	}
	return nil
}

// Wake 非阻塞唤醒 dispatcher 立即检查 frontier（planner 产新意图 / 任务恢复 / worker 空闲时调用）。
func (d *taskDispatcher) Wake() {
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

// Run 独占执行本任务的批量领取循环：无论挂了 3 个还是 1000 个 worker，
// 本任务对 DB 的 frontier 领取并发恒为 1。
func (d *taskDispatcher) Run(ctx context.Context) {
	defer close(d.done)
	idlePoll := workerIdlePollMin
	t := d.task
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// 计算本次可安全领取的批量上限 = min(空闲 worker 数, 剩余缓冲容量, dispatchClaimBatchMax)。
		// 没有空闲 worker 时先阻塞等待回槽，避免满载时反复调用 snapshotFor / TaskStatus。
		idle := int(d.idleCount.Load())
		freeBuf := cap(d.workCh) - len(d.workCh)
		want := idle
		if want > freeBuf {
			want = freeBuf
		}
		if want > dispatchClaimBatchMax {
			want = dispatchClaimBatchMax
		}
		if want <= 0 {
			if d.e.IsDeleting(t.ID) {
				return
			}
			// 所有 worker 都在忙（或缓冲区已满），等待某个 worker 完工回槽或短暂超时
			if waitCtxOrWake(ctx, d.wakeCh, 500*time.Millisecond) {
				return
			}
			continue
		}
		// 宿主机高压自适应节流：CPU/内存进入高位时平滑收窄本轮派发量，防止 1000+ worker
		// 瞬间起跑把机器拖入 OOM/抖动；压力回落后自动恢复满速。
		activeWorkers := d.workers - idle
		if activeWorkers < 0 {
			activeWorkers = 0
		}
		var pressurePaused bool
		want, pressurePaused = dispatchLimitForPressure(want, activeWorkers, d.workers, sysPressure.Level())
		if pressurePaused || want <= 0 {
			if d.e.IsDeleting(t.ID) {
				return
			}
			if waitCtxOrWake(ctx, d.wakeCh, 1500*time.Millisecond) {
				return
			}
			continue
		}
		_, worker := d.e.snapshotFor(t)
		if worker == nil || d.e.IsPaused(t.ID) || d.e.isSettling(t.ID) || isTerminalStatus(d.e.m.TaskStatus(t.ID)) {
			if d.e.IsDeleting(t.ID) {
				return
			}
			if waitCtxOrWake(ctx, d.wakeCh, workerIdlePark) {
				return
			}
			idlePoll = workerIdlePollMin
			continue
		}
		if d.e.IsDeleting(t.ID) {
			return
		}

		if !d.e.beginTaskOperation(t.ID) {
			return
		}
		nodes, err := t.Store.ClaimNextIntentsBatch("pool", want)
		d.e.decInflight(t.ID)
		if err != nil {
			// 连接池被永久关闭（进程收尾 / 测试掀库）：继续退避重试毫无意义，
			// 只会永久空转刷日志 —— 直接退出，把日志留一行。
			if isDBClosedErr(err) {
				log.Printf("[dispatcher] task %s DB 已关闭，派发器退出: %v", t.ID, err)
				return
			}
			log.Printf("[dispatcher] task %s 批量领取意图失败: %v", t.ID, err)
			if waitCtxOrWake(ctx, d.wakeCh, idlePoll) {
				return
			}
			idlePoll = min(idlePoll*2, workerIdlePollMax)
			continue
		}
		if len(nodes) == 0 {
			if waitCtxOrWake(ctx, d.wakeCh, idlePoll) {
				return
			}
			idlePoll = min(idlePoll*2, workerIdlePollMax)
			continue
		}

		// 领到了 → 重置退避并立刻投递给空闲 worker；若中途收到 ctx 取消，把未投出的回退为 open。
		idlePoll = workerIdlePollMin
		for i, n := range nodes {
			select {
			case d.workCh <- dispatchedIntent{node: n}:
			case <-ctx.Done():
				for _, rem := range nodes[i:] {
					_ = transitionIntentState(t.Store, rem.ID, "running", "open")
				}
				return
			}
		}
	}
}

func waitCtxOrWake(ctx context.Context, wake <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-wake:
		return false
	case <-timer.C:
		return false
	}
}

// ---------------------------------------------------------------------------
// taskStateWriter：按任务合批落库意图状态 CAS（running → done/exhausted/…）
// ---------------------------------------------------------------------------

type stateCASReq struct {
	op   db.IntentStateCAS
	done chan stateCASRes
}

type stateCASRes struct {
	changed bool
	err     error
}

type taskStateWriter struct {
	task *Task
	ch   chan stateCASReq
	stop chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

func (e *Engine) stateWriterFor(t *Task) *taskStateWriter {
	if v, ok := e.stateWriters.Load(t.ID); ok {
		return v.(*taskStateWriter)
	}
	w := &taskStateWriter{
		task: t,
		ch:   make(chan stateCASReq, stateQueueCapacity),
		stop: make(chan struct{}),
	}
	actual, loaded := e.stateWriters.LoadOrStore(t.ID, w)
	if loaded {
		return actual.(*taskStateWriter)
	}
	w.wg.Add(1)
	go w.loop()
	return w
}

func (e *Engine) stopStateWriter(taskID string) {
	if v, ok := e.stateWriters.LoadAndDelete(taskID); ok {
		v.(*taskStateWriter).Close()
	}
}

func (w *taskStateWriter) Close() {
	w.once.Do(func() {
		close(w.stop)
		w.wg.Wait()
	})
}

func (w *taskStateWriter) CompareAndSet(intentID int64, expected, state string) (bool, error) {
	req := stateCASReq{
		op:   db.IntentStateCAS{ID: intentID, Expected: expected, State: state},
		done: make(chan stateCASRes, 1),
	}
	select {
	case w.ch <- req:
	case <-w.stop:
		return w.task.Store.CompareAndSetIntentState(intentID, expected, state)
	}
	res := <-req.done
	return res.changed, res.err
}

func (w *taskStateWriter) loop() {
	defer w.wg.Done()
	batch := make([]stateCASReq, 0, stateBatchMaxSize)
	timer := time.NewTimer(stateBatchMaxWait)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		// 同一批内若有重复 intentID，拆出后者逐条兜底，防止 VALUES 同一行被多次匹配
		seen := make(map[int64]bool, len(batch))
		unique := make([]stateCASReq, 0, len(batch))
		var dups []stateCASReq
		for _, r := range batch {
			if seen[r.op.ID] {
				dups = append(dups, r)
				continue
			}
			seen[r.op.ID] = true
			unique = append(unique, r)
		}
		if len(unique) == 1 {
			ok, err := w.task.Store.CompareAndSetIntentState(unique[0].op.ID, unique[0].op.Expected, unique[0].op.State)
			unique[0].done <- stateCASRes{changed: ok, err: err}
		} else if len(unique) > 1 {
			ops := make([]db.IntentStateCAS, len(unique))
			for i := range unique {
				ops[i] = unique[i].op
			}
			changed, err := w.task.Store.CompareAndSetIntentStatesBatch(ops)
			if err == nil {
				for _, r := range unique {
					r.done <- stateCASRes{changed: changed[r.op.ID]}
				}
			} else {
				for _, r := range unique {
					ok, e1 := w.task.Store.CompareAndSetIntentState(r.op.ID, r.op.Expected, r.op.State)
					r.done <- stateCASRes{changed: ok, err: e1}
				}
			}
		}
		for _, r := range dups {
			ok, err := w.task.Store.CompareAndSetIntentState(r.op.ID, r.op.Expected, r.op.State)
			r.done <- stateCASRes{changed: ok, err: err}
		}
		batch = batch[:0]
	}

	for {
		select {
		case <-w.stop:
			for {
				select {
				case req := <-w.ch:
					batch = append(batch, req)
					if len(batch) >= stateBatchMaxSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		case req := <-w.ch:
			batch = append(batch, req)
		drainNow:
			for len(batch) < stateBatchMaxSize {
				select {
				case more := <-w.ch:
					batch = append(batch, more)
				default:
					break drainNow
				}
			}
			if len(batch) < stateBatchMaxSize {
				resetPlannerTimer(timer, stateBatchMaxWait)
			waitMore:
				for len(batch) < stateBatchMaxSize {
					select {
					case more := <-w.ch:
						batch = append(batch, more)
					case <-timer.C:
						break waitMore
					case <-w.stop:
						flush()
						return
					}
				}
			}
			flush()
		}
	}
}
