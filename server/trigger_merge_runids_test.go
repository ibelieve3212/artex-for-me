package server

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 合并触发时的 runIDs 传递。
//
// 为什么单拎出来测：合并把 N 条触发缩成 1 次运行，封账却是按 runIDs 逐条封的。
// 如果合并丢了某条 id，那条就永远停在 pending —— 而且症状非常隐蔽：
//   · 每次启动日志都显示「捡回 N 条」，看起来一切正常；
//   · 实际上每重启一次就把同一件事重跑一遍，烧 token；
//   · 界面上看不出任何异常（会话、结果都在）。
// 旧测试只验合并后的消息拼接（task goal 只出现一次），完全没碰 runIDs。

func firesWithRunIDs(ids ...int64) []triggeredRun {
	items := make([]triggeredRun, len(ids))
	for i, id := range ids {
		items[i] = triggeredRun{
			agentKey: "kb_curator", taskID: 72, taskDesc: "d", taskGoal: "g",
			message: "event", mergeable: true, runIDs: []int64{id},
		}
	}
	return items
}

func assertRunIDs(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("runIDs 应为 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("runIDs 应为 %v，实际 %v（第 %d 位不符）", want, got, i)
		}
	}
}

// by_task 合并：三条合成一条，id 一个都不能少，顺序保持。
func TestMergeTriggeredRunsCollectsRunIDs(t *testing.T) {
	out := mergeTriggeredRuns(firesWithRunIDs(11, 12, 13))
	assertRunIDs(t, out.runIDs, 11, 12, 13)
}

// all 合并：同上。
func TestMergeAllRunsCollectsRunIDs(t *testing.T) {
	out := mergeAllRuns(firesWithRunIDs(21, 22, 23, 24))
	assertRunIDs(t, out.runIDs, 21, 22, 23, 24)
}

// 只有一条时两个合并函数都直接返回原 item —— 走的是不同分支（early return），
// 也必须保住 id。这条防的是有人把 early return 改成重建 struct 却忘了搬 runIDs。
func TestMergeSingleKeepsRunID(t *testing.T) {
	assertRunIDs(t, mergeTriggeredRuns(firesWithRunIDs(31)).runIDs, 31)
	assertRunIDs(t, mergeAllRuns(firesWithRunIDs(32)).runIDs, 32)
}

// 跨任务合并（merge_all）时，id 要按「首次出现的任务分组」后的顺序收集，
// 不能因为重排就漏掉或重复。
func TestMergeAllRunsCollectsRunIDsAcrossTasks(t *testing.T) {
	mk := func(taskID, runID int64) triggeredRun {
		return triggeredRun{agentKey: "a", taskID: taskID, taskDesc: "d", taskGoal: "g",
			message: "body", mergeable: true, runIDs: []int64{runID}}
	}
	// A(1) B(2) A(3) B(4) → 分组后是 A,B,A,B 的内容顺序，但 id 必须四个都在。
	out := mergeAllRuns([]triggeredRun{mk(1, 1), mk(2, 2), mk(1, 3), mk(2, 4)})
	got := map[int64]int{}
	for _, id := range out.runIDs {
		got[id]++
	}
	for _, id := range []int64{1, 2, 3, 4} {
		if got[id] != 1 {
			t.Fatalf("runID %d 应恰好出现一次，实际出现 %d 次（全部: %v）", id, got[id], out.runIDs)
		}
	}
	if len(out.runIDs) != 4 {
		t.Fatalf("应有 4 个 runID，实际 %d 个: %v", len(out.runIDs), out.runIDs)
	}
}

// 落库失败的那条 runIDs 为空（只有内存），合并时不能被它拖成空。
// 反过来也不能凭空造出个 0 —— 0 会让 FinishTriggerRun 静默跳过（id<=0 直接 return），
// 看起来封账了其实什么都没封。
func TestCollectRunIDsToleratesMissingIDs(t *testing.T) {
	items := []triggeredRun{
		{agentKey: "a", message: "m1", runIDs: nil},        // 落库失败
		{agentKey: "a", message: "m2", runIDs: []int64{7}}, // 落库成功
		{agentKey: "a", message: "m3", runIDs: nil},        // 落库失败
	}
	out := mergeAllRuns(items)
	assertRunIDs(t, out.runIDs, 7)
	for _, id := range out.runIDs {
		if id <= 0 {
			t.Fatalf("runIDs 里出现了非法 id %d（FinishTriggerRun 会静默跳过它）: %v", id, out.runIDs)
		}
	}
}

// 队列级的真实路径：nextTriggerRun 决定「取哪几条合并」，runIDs 必须跟着走。
// 这条覆盖 pumpLocked → nextTriggerRun → merge 的接线，而不只是 merge 函数本身。
func TestNextTriggerRunByTaskKeepsAllRunIDs(t *testing.T) {
	s := &Server{triggerQ: map[string][]triggeredRun{}}
	s.triggerQ["kb_curator"] = firesWithRunIDs(41, 42, 43)
	cfg := triggerBehavior{runMode: "serial", mergeMode: "by_task", maxParallel: 5}

	out := s.nextTriggerRun("kb_curator", cfg)
	assertRunIDs(t, out.runIDs, 41, 42, 43)
	if len(s.triggerQ["kb_curator"]) != 0 {
		t.Fatalf("同任务的触发都该被合并取出，队列应清空，实际剩 %d 条",
			len(s.triggerQ["kb_curator"]))
	}
}

// by_task 合并只吃同任务的；别的任务留在队列里，下次还要能带出自己的 id。
func TestNextTriggerRunByTaskLeavesOtherTasks(t *testing.T) {
	s := &Server{triggerQ: map[string][]triggeredRun{}}
	a1 := triggeredRun{agentKey: "a", taskID: 1, message: "m", mergeable: true, runIDs: []int64{51}}
	a2 := triggeredRun{agentKey: "a", taskID: 1, message: "m", mergeable: true, runIDs: []int64{52}}
	b1 := triggeredRun{agentKey: "a", taskID: 2, message: "m", mergeable: true, runIDs: []int64{53}}
	s.triggerQ["a"] = []triggeredRun{a1, a2, b1}
	cfg := triggerBehavior{runMode: "serial", mergeMode: "by_task", maxParallel: 5}

	out := s.nextTriggerRun("a", cfg)
	assertRunIDs(t, out.runIDs, 51, 52)
	rest := s.triggerQ["a"]
	if len(rest) != 1 {
		t.Fatalf("另一任务的那条应留在队列里，实际剩 %d 条", len(rest))
	}
	assertRunIDs(t, rest[0].runIDs, 53)
}

// merge_mode=none / parallel：一条一条跑，各自带自己的 id。
func TestNextTriggerRunNoMergeKeepsRunID(t *testing.T) {
	for _, cfg := range []triggerBehavior{
		{runMode: "serial", mergeMode: "none"},
		{runMode: "parallel", mergeMode: "all", maxParallel: 5},
	} {
		s := &Server{triggerQ: map[string][]triggeredRun{}}
		s.triggerQ["a"] = firesWithRunIDs(61, 62)
		out := s.nextTriggerRun("a", cfg)
		assertRunIDs(t, out.runIDs, 61)
		if n := len(s.triggerQ["a"]); n != 1 {
			t.Fatalf("%s/%s: 应只取一条，队列剩 1 条，实际剩 %d 条", cfg.runMode, cfg.mergeMode, n)
		}
	}
}

// 真正的后果验证：合并跑完之后，这一组 id 必须全部离开 pending。
//
// 这条是给「静默反复续跑」上的锁。它先造 3 条真实的 trigger_runs 行，把它们
// 合成一条 trigger_runs（合并三条触发的产物），然后照 runTriggeredRun 的
// defer 做法逐条封账，最后查 UnfinishedTriggerRuns —— 只要有一条漏封，
// 它就会出现在列表里，也就是下次启动会被再跑一遍。
func TestMergedRunLeavesNoRowsUnfinished(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err := pg.EnsureTriggerRunsTable(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM trigger_runs WHERE agent_key LIKE 'mergeids-%'`) })
	_, _ = pg.Exec(`DELETE FROM trigger_runs WHERE agent_key LIKE 'mergeids-%'`)

	// 造三条真实行，串成一次合并。
	var items []triggeredRun
	var allIDs []int64
	for i := 0; i < 3; i++ {
		id, err := pg.EnqueueTriggerRun(&db.TriggerRun{
			AgentKey: "mergeids-kb_curator", Title: "t", Message: "m", TaskID: 72, Mergeable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		allIDs = append(allIDs, id)
		items = append(items, triggeredRun{
			agentKey: "mergeids-kb_curator", taskID: 72, taskDesc: "d", taskGoal: "g",
			message: "event", mergeable: true, runIDs: []int64{id},
		})
	}

	merged := mergeTriggeredRuns(items)
	// 刻意不先断言 merged.runIDs == allIDs —— 断言会提前拦下变异，
	// 让下面「是否真有行漏封」的后果检查永远跑不到。这里只照着
	// runTriggeredRun 的做法封 merged.runIDs，然后让 UnfinishedTriggerRuns 说话。
	for _, id := range merged.runIDs {
		if err := pg.FinishTriggerRun(id, "done", ""); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := pg.UnfinishedTriggerRuns()
	if err != nil {
		t.Fatal(err)
	}
	leftover := map[int64]bool{}
	for _, r := range rows {
		leftover[r.ID] = true
	}
	for _, id := range allIDs {
		if leftover[id] {
			t.Fatalf("合并运行结束后 run %d 仍停在未完成状态 —— 下次启动会被重复续跑（本次共 %d 条合并）",
				id, len(allIDs))
		}
	}
}

// 续跑条目不能被合并掉。
//
// 一条被打断后捡回来的触发带着 resumeConvID —— 它必须回到原会话，那里才有上次的
// transcript。合并会把多条并成一条扔进**新**会话（mergeAllRuns 只搬 runIDs，
// 不搬会话），被并掉的那几条既丢上文又要从头重做。
// 实测：3 条 running 行同时续跑，合并模式下只有 1 条回了原会话。
func TestNextTriggerRunDoesNotMergeResumedConversations(t *testing.T) {
	// mergeMode=all：续跑条目各自单跑，新活照旧合并。
	s := &Server{triggerQ: map[string][]triggeredRun{
		"a": {
			{agentKey: "a", message: "继续 1", runIDs: []int64{1}, resumeConvID: 100},
			{agentKey: "a", message: "继续 2", runIDs: []int64{2}, resumeConvID: 200},
			{agentKey: "a", message: "新活 1", runIDs: []int64{3}},
			{agentKey: "a", message: "新活 2", runIDs: []int64{4}},
		},
	}}
	cfg := triggerBehavior{runMode: "serial", mergeMode: "all"}

	// 第一条是续跑条目 → 必须单跑，且保留自己的会话。
	first := s.nextTriggerRun("a", cfg)
	if first.resumeConvID != 100 {
		t.Fatalf("第一条续跑条目应保留会话 100，实际 %d", first.resumeConvID)
	}
	if len(first.runIDs) != 1 {
		t.Fatalf("续跑条目不该被合并，runIDs 应只有 1 个，实际 %v", first.runIDs)
	}

	// 第二条也是续跑条目 → 同样单跑，不能和后面的新活并在一起。
	second := s.nextTriggerRun("a", cfg)
	if second.resumeConvID != 200 || len(second.runIDs) != 1 {
		t.Fatalf("第二条续跑条目应单跑并保留会话 200，实际 conv=%d runIDs=%v",
			second.resumeConvID, second.runIDs)
	}

	// 剩下的新活才合并。
	third := s.nextTriggerRun("a", cfg)
	if third.resumeConvID != 0 {
		t.Fatalf("新活合并后不该带 resumeConvID，实际 %d", third.resumeConvID)
	}
	if len(third.runIDs) != 2 {
		t.Fatalf("两条新活应合并成一条（runIDs 2 个），实际 %v", third.runIDs)
	}

	// by_task 分支同样不能把续跑条目卷进去。
	s2 := &Server{triggerQ: map[string][]triggeredRun{
		"b": {
			{agentKey: "b", message: "m1", runIDs: []int64{11}, taskID: 7, mergeable: true},
			{agentKey: "b", message: "m2", runIDs: []int64{12}, taskID: 7, mergeable: true, resumeConvID: 9},
			{agentKey: "b", message: "m3", runIDs: []int64{13}, taskID: 7, mergeable: true},
		},
	}}
	got := s2.nextTriggerRun("b", triggerBehavior{runMode: "serial", mergeMode: "by_task"})
	if len(got.runIDs) != 2 {
		t.Fatalf("by_task 只该合并两条没带会话的活，实际 %v", got.runIDs)
	}
	for _, id := range got.runIDs {
		if id == 12 {
			t.Fatal("带 resumeConvID 的条目被卷进合并组了 —— 它会丢掉原会话")
		}
	}
	// 它必须还在队列里，不能凭空消失。
	left := s2.triggerQ["b"]
	found := false
	for _, it := range left {
		if it.resumeConvID == 9 {
			found = true
		}
	}
	if !found {
		t.Fatal("被排出的续跑条目必须留在队列里等着单跑，不能丢")
	}
}

// 续跑条目单跑时，消息必须是「接着上文」的版本，不能变成合并后的拼接稿。
func TestResumedRunKeepsItsOwnMessage(t *testing.T) {
	s := &Server{triggerQ: map[string][]triggeredRun{
		"a": {{agentKey: "a", message: "原始那条", runIDs: []int64{1}, resumeConvID: 55}},
	}}
	got := s.nextTriggerRun("a", triggerBehavior{runMode: "serial", mergeMode: "all"})
	if got.message != "原始那条" {
		t.Fatalf("续跑条目应保留自己的原始消息，实际 %q", got.message)
	}
	if got.resumeConvID != 55 {
		t.Fatalf("会话必须保住，实际 %d", got.resumeConvID)
	}
}
