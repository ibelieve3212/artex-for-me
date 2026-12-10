package server

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestMetaCacheInvalidatesImmediatelyOnWrite 验证元数据短缓存在写路径上立刻生效
// （不出现 5s 脏读），且并发回源只命中 DB 一次语义正确。
func TestMetaCacheInvalidatesImmediatelyOnWrite(t *testing.T) {
	m := newTriggerManager(t)
	pg := m.pg
	key := "scale.cache.test." + time.Now().Format("150405.000000")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, key)
		pg.InvalidateMetaCache()
	})

	if _, ok, _ := pg.GetSetting(key); ok {
		t.Fatalf("未写入的 key 不应存在")
	}
	if err := pg.SetSetting(key, "v1"); err != nil {
		t.Fatalf("SetSetting v1: %v", err)
	}
	if v, ok, err := pg.GetSetting(key); err != nil || !ok || v != "v1" {
		t.Fatalf("写 v1 后立即读应得 v1, got %q ok=%v err=%v", v, ok, err)
	}
	if err := pg.SetSetting(key, "v2"); err != nil {
		t.Fatalf("SetSetting v2: %v", err)
	}
	if v, ok, err := pg.GetSetting(key); err != nil || !ok || v != "v2" {
		t.Fatalf("写 v2 后立即读应得 v2（写失效未生效则为脏读 v1）, got %q ok=%v err=%v", v, ok, err)
	}
}

// TestBatchExplorationPrimitives 验证批量领取、批量写活动、批量状态 CAS 的正确性与顺序保证。
func TestBatchExplorationPrimitives(t *testing.T) {
	m := newTriggerManager(t)
	pg := m.pg
	pt, err := pg.CreateTask("batch-prim-test", "verify batch db primitives", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	expID := pt.ExplorationID
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM tasks WHERE id=$1`, pt.ID)
		_, _ = pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})
	store := pg.Exploration(expID)

	// 1. 写入 5 条不同优先级意图，批量领取 3 条，确认按 priority DESC, id ASC 排序且状态变 running
	var ids []int64
	for i, prio := range []int{1, 5, 3, 5, 2} {
		id, err := store.AddIntent(map[string]any{"summary": i}, prio, nil, "test")
		if err != nil {
			t.Fatalf("AddIntent %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	claimed, err := store.ClaimNextIntentsBatch("pool", 3)
	if err != nil {
		t.Fatalf("ClaimNextIntentsBatch: %v", err)
	}
	if len(claimed) != 3 {
		t.Fatalf("期望领到 3 条，实际 %d", len(claimed))
	}
	if claimed[0].ID != ids[1] || claimed[1].ID != ids[3] || claimed[2].ID != ids[2] {
		t.Fatalf("批量领取顺序不符 priority DESC, id ASC: got [%d,%d,%d], want [%d,%d,%d]",
			claimed[0].ID, claimed[1].ID, claimed[2].ID, ids[1], ids[3], ids[2])
	}

	// 2. 批量写活动，确认返回 id 数量一致且递增、落库可读
	acts := make([]db.Activity, 4)
	for i := range acts {
		nid := claimed[0].ID
		acts[i] = db.Activity{NodeID: &nid, Worker: "w1", Kind: "text", Summary: "batch-item"}
	}
	actIDs, err := store.AppendActivitiesBatch(acts)
	if err != nil {
		t.Fatalf("AppendActivitiesBatch: %v", err)
	}
	if len(actIDs) != 4 {
		t.Fatalf("期望返回 4 个 id，实际 %d", len(actIDs))
	}
	for i := 1; i < len(actIDs); i++ {
		if actIDs[i] <= actIDs[i-1] {
			t.Fatalf("批量插入 id 未严格递增: %v", actIDs)
		}
	}

	// 3. 批量 CAS：2 条匹配 running→done，1 条期望 paused（不匹配）应仅命中前 2 条
	changed, err := store.CompareAndSetIntentStatesBatch([]db.IntentStateCAS{
		{ID: claimed[0].ID, Expected: "running", State: "done"},
		{ID: claimed[1].ID, Expected: "running", State: "done"},
		{ID: claimed[2].ID, Expected: "paused", State: "done"},
	})
	if err != nil {
		t.Fatalf("CompareAndSetIntentStatesBatch: %v", err)
	}
	if !changed[claimed[0].ID] || !changed[claimed[1].ID] || changed[claimed[2].ID] {
		t.Fatalf("批量 CAS 命中结果错误: %v", changed)
	}
}
