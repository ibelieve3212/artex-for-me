package db

import (
	"sync"
	"testing"
)

// ClaimNextIntent 的回归：并发领取绝不能把同一条意图发给两个 worker，空 frontier
// 要返回 (nil, nil) 而不是错误。
//
// 这条查询为什么值得单独测：worker 空闲时每轮都在调它（见 engine.workerLoop 的
// 退避），旧写法是「Frontier(20) 拉整行 + 逐行 UPDATE」，任务一多就把连接池吃满，
// WebUI 的请求只能排队——用户看到的「任务多了打不开页面」。新写法把两件事压成一条
// UPDATE…RETURNING + FOR UPDATE SKIP LOCKED，语义必须在这里钉死。
func TestClaimNextIntentNoDoubleClaim(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) - skipping", err)
	}
	defer d.Close()

	task, err := d.CreateTask("claim-next-intent", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	store := d.Exploration(task.ExplorationID)

	// 空 frontier：正常「没活干」，不是错误。
	if n, err := store.ClaimNextIntent("w"); err != nil || n != nil {
		t.Fatalf("空 frontier 应回 (nil,nil)，实际 (%v,%v)", n, err)
	}

	const intents = 8
	for i := 0; i < intents; i++ {
		if _, err := store.AddIntent(map[string]any{"summary": "probe", "description": "probe"}, i, nil, "test"); err != nil {
			t.Fatalf("add intent: %v", err)
		}
	}

	var (
		mu    sync.Mutex
		seen  = map[int64]string{}
		dupes int
		wg    sync.WaitGroup
	)
	for w := 0; w < 24; w++ { // 三倍于意图数的并发领取者
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			owner := "worker-" + string(rune('a'+id))
			for {
				n, err := store.ClaimNextIntent(owner)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if n == nil {
					return
				}
				mu.Lock()
				if prev, ok := seen[n.ID]; ok {
					dupes++
					t.Errorf("意图 %d 被重复领取：%s 与 %s", n.ID, prev, owner)
				}
				seen[n.ID] = owner
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	if dupes != 0 {
		t.Fatalf("发生 %d 次重复领取", dupes)
	}
	if len(seen) != intents {
		t.Fatalf("应领到 %d 条意图，实际 %d", intents, len(seen))
	}
	// 全部领完后 frontier 必须空。
	if n, err := store.ClaimNextIntent("late"); err != nil || n != nil {
		t.Fatalf("领完后应回 (nil,nil)，实际 (%v,%v)", n, err)
	}
}
