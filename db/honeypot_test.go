package db

import (
	"encoding/json"
	"math"
	"testing"
)

// 这一组守 db 层的两条语义：
//  1. 取最高分而不是覆盖 —— 同一资产多轮登记，某轮没拿到 banner 是 0 分，
//     覆盖会把上一轮的高分抹掉，疑似蜜罐标记时有时无。
//  2. 证据合并去重 —— 同一个 banner 命中两次不该出现两条一样的证据。

func TestMergeHoneypotEvidenceDedup(t *testing.T) {
	cases := []struct {
		name     string
		existing string
		add      []string
		want     []string
	}{
		{"空旧值", "", []string{"a(B, 0.9)"}, []string{"a(B, 0.9)"}},
		{"去重", `["a(B, 0.9)"]`, []string{"a(B, 0.9)", "c(D, 0.8)"}, []string{"a(B, 0.9)", "c(D, 0.8)"}},
		{"旧值不是合法 JSON", `not-json`, []string{"a(B, 0.9)"}, []string{"a(B, 0.9)"}},
		{"两边都空", "", nil, nil},
		{"跳过空串", "", []string{"", "a(B, 0.9)", ""}, []string{"a(B, 0.9)"}},
	}
	for _, c := range cases {
		got := MergeHoneypotEvidence(c.existing, c.add)
		var gotItems []string
		if got != "" {
			if err := json.Unmarshal([]byte(got), &gotItems); err != nil {
				t.Errorf("%s: 结果不是合法 JSON 数组: %q", c.name, got)
				continue
			}
		}
		if len(gotItems) != len(c.want) {
			t.Errorf("%s: got %v want %v", c.name, gotItems, c.want)
			continue
		}
		for i := range c.want {
			if gotItems[i] != c.want[i] {
				t.Errorf("%s: 第 %d 项 got %q want %q", c.name, i, gotItems[i], c.want[i])
			}
		}
	}
}

// TestSetHoneypotScoreTakesMax 用真实库验「取最高分 + 证据不丢」。
func TestSetHoneypotScoreTakesMax(t *testing.T) {
	d, as := testStore(t)
	taskID := insertTestTask(t, d)

	assetID, err := as.UpsertOtherService(UpsertOtherServiceReq{
		IP: "203.0.113.77", Port: 22, ServiceName: "ssh", TaskID: taskID,
	})
	if err != nil {
		t.Fatalf("建资产失败: %v", err)
	}
	t.Cleanup(func() { cleanupAsset(t, d, assetID) })

	// 第一轮：高分命中
	if err := as.SetHoneypotScore(assetID, 0.99, []string{"cowrie_default_ssh_banner(Cowrie, 0.99)"}); err != nil {
		t.Fatalf("写高分失败: %v", err)
	}
	// 第二轮：低分（这轮只拿到端口，没有 banner）—— 不许把高分抹掉
	if err := as.SetHoneypotScore(assetID, 0.3, []string{"opencanary_default_ftp_banner(OpenCanary, 0.60)"}); err != nil {
		t.Fatalf("写低分失败: %v", err)
	}
	var score float64
	var evidence string
	if err := d.DB.QueryRow(`SELECT honeypot_score, COALESCE(honeypot_evidence,'') FROM assets WHERE id=$1`, assetID).
		Scan(&score, &evidence); err != nil {
		t.Fatalf("回读失败: %v", err)
	}
	// honeypot_score 是 REAL（float32），0.99 读回是 0.9900000095367432，
	// 直接比字面量必然不等 —— 用容差比。
	if !almostEqual(score, 0.99) {
		t.Errorf("低分覆盖了高分: score=%.6f，应为 0.99", score)
	}
	var items []string
	if err := json.Unmarshal([]byte(evidence), &items); err != nil {
		t.Fatalf("证据不是 JSON 数组: %q", evidence)
	}
	if len(items) != 2 {
		t.Errorf("两轮证据应合并为 2 条，实际 %d 条: %v", len(items), items)
	}

	// 第三轮：同分同证据 —— 不该产生写操作（这里只验结果不变）
	if err := as.SetHoneypotScore(assetID, 0.99, []string{"cowrie_default_ssh_banner(Cowrie, 0.99)"}); err != nil {
		t.Fatalf("重复写失败: %v", err)
	}
	var score2 float64
	var evidence2 string
	_ = d.DB.QueryRow(`SELECT honeypot_score, COALESCE(honeypot_evidence,'') FROM assets WHERE id=$1`, assetID).Scan(&score2, &evidence2)
	if !almostEqual(score2, 0.99) || evidence2 != evidence {
		t.Errorf("重复写入改动了行: score %.6f->%.6f evidence(len %d)->%q(len %d)->%q",
			score, score2, len(evidence), evidence, len(evidence2), evidence2)
	}
}

// TestHoneypotAssetsByTask 验 planner 态势查询：只返回有信号的、按分降序。
func TestHoneypotAssetsByTask(t *testing.T) {
	d, as := testStore(t)
	taskID := insertTestTask(t, d)

	lo, err := as.UpsertOtherService(UpsertOtherServiceReq{IP: "203.0.113.88", Port: 21, ServiceName: "ftp", TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	hi, err := as.UpsertOtherService(UpsertOtherServiceReq{IP: "203.0.113.89", Port: 22, ServiceName: "ssh", TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := as.UpsertOtherService(UpsertOtherServiceReq{IP: "203.0.113.90", Port: 23, ServiceName: "telnet", TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range []int64{lo, hi, quiet} {
			cleanupAsset(t, d, id)
		}
	})

	if err := as.SetHoneypotScore(lo, 0.7, []string{"weak_sig(P, 0.70)"}); err != nil {
		t.Fatal(err)
	}
	if err := as.SetHoneypotScore(hi, 0.95, []string{"strong_sig(P, 0.95)"}); err != nil {
		t.Fatal(err)
	}
	// quiet 不打分，应被排除

	got, err := as.HoneypotAssetsByTask(taskID, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应返回 2 条有信号的资产，实际 %d 条: %+v", len(got), got)
	}
	if got[0].ID != hi || got[1].ID != lo {
		t.Errorf("排序错: 期望高分在前 (hi=%d, lo=%d)，实际 %d,%d", hi, lo, got[0].ID, got[1].ID)
	}
	if got[0].Label != "203.0.113.89:22" {
		t.Errorf("Label 格式错: %q", got[0].Label)
	}
	if got[0].Evidence != `["strong_sig(P, 0.95)"]` {
		t.Errorf("Evidence 错: %q", got[0].Evidence)
	}
}

// almostEqual 是 REAL（float32）列的容差比较。
func almostEqual(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// insertTestTask 建一个最小任务行（测试用）。tasks 必须挂 exploration，先建一条。
func insertTestTask(t *testing.T, d *DB) int64 {
	t.Helper()
	var expID int64
	if err := d.DB.QueryRow(`INSERT INTO explorations (goal) VALUES ('蜜罐测试') RETURNING id`).Scan(&expID); err != nil {
		t.Fatalf("建 exploration 失败: %v", err)
	}
	var id int64
	err := d.DB.QueryRow(
		`INSERT INTO tasks (name, description, goal, status, exploration_id)
		 VALUES ('蜜罐测试', '', '测 honeypot', 'running', $1) RETURNING id`, expID).Scan(&id)
	if err != nil {
		d.DB.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() {
		d.DB.Exec(`DELETE FROM tasks WHERE id=$1`, id)
		d.DB.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})
	return id
}

// cleanupAsset 删测试资产（task 删除后 task_ids 关联已断，单独清）。
func cleanupAsset(t *testing.T, d *DB, id int64) {
	t.Helper()
	d.DB.Exec(`DELETE FROM assets WHERE id=$1`, id)
}
