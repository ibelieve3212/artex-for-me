package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/guard"
)

// TestDispatcherExitsWhenDBClosed 锁住「数据库永久不可用 → 派发器必须退出」这条语义。
//
// 背景：1000 worker 压测日志里反复刷
//
//	[dispatcher] task 58 批量领取意图失败: sql: database is closed
//
// `sql: database is closed` 只由 sql.DB.Close() 产生，是进程级终态 —— 拿到它继续
// 退避重试毫无意义，只会让派发器永久空转刷日志（生产上出现在进程收尾阶段；测试里
// 会污染整包日志并让 goroutine 悬着）。瞬时故障（连接被重置、池耗尽超时）不在此列，
// 那些必须继续重试。
//
// 判据：关库后派发器的 done 通道必须在 5s 内关闭。
func TestDispatcherExitsWhenDBClosed(t *testing.T) {
	m := newTriggerManager(t)
	taskRow, err := m.pg.CreateTask("dispatch-exit-test", "db closed -> dispatcher exits", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	expID := taskRow.ExplorationID
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskRow.ID)
		_, _ = m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	taskID := fmt.Sprintf("%d", taskRow.ID)
	// 故意不种任何意图：worker 全部空转，派发器每轮都会去领活（query 走 DB），
	// 库一关就必然拿到 "sql: database is closed"。
	task := &Task{
		ID:     taskID,
		ExpID:  expID,
		Goal:   "db closed -> dispatcher exits",
		Store:  m.pg.Exploration(expID),
		Guard:  guard.New(),
		notify: make(chan struct{}, 1),
	}
	task.updateLifecycle(func(st *taskLifecycleState) { st.Status = "running" })
	m.mu.Lock()
	m.tasks[taskID] = task
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		delete(m.tasks, taskID)
		m.mu.Unlock()
	})

	origWorkers := m.Workers()
	if err := m.SetWorkers(4); err != nil {
		t.Fatalf("SetWorkers: %v", err)
	}
	t.Cleanup(func() { _ = m.SetWorkers(origWorkers) })

	prov := &stubScaleProvider{}
	workDir := t.TempDir()
	wk := agent.NewWorker(prov, "stub-scale", workDir, nil, 128000, 2)
	pl := agent.NewPlanner(prov, "stub-scale", workDir, nil, 128000, 1)

	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return pl, wk })
	e.SetReadiness(func() bool { return true })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Run(ctx, task)

	// 等派发器注册 + 真正开始循环（先让它成功跑完至少一轮 claim，确保是在
	// 「正常态」下被关库打断，而不是压根没起来）。
	var done <-chan struct{}
	for i := 0; i < 100; i++ {
		if d := e.dispatcherDone(taskID); d != nil {
			done = d
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if done == nil {
		t.Fatalf("派发器没有注册（task %s）", taskID)
	}
	time.Sleep(200 * time.Millisecond) // 让空闲 workers 进入阻塞等待，idleCount>0

	// 关库：此后每次 claim 都必然返回 "sql: database is closed"。
	if err := m.pg.Close(); err != nil {
		t.Fatalf("关闭 DB 失败: %v", err)
	}

	select {
	case <-done:
		t.Logf("派发器在库关闭后正常退出（未空转）")
	case <-time.After(5 * time.Second):
		t.Fatalf("库已关闭 5s，派发器仍未退出：它会在 \"sql: database is closed\" 上永久退避空转刷日志")
	}
}
