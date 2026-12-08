package agent

// 这一组是端到端：走真实的 insert_assets 工具入口，验证「资产落库 → 蜜罐
// 签名评估 → 回写 honeypot_score」整条链路，而不是直接调 evaluateHoneypot。
// 直接调函数只能证明函数能跑；走工具入口才能证明挂点接对了、字段传对了。

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// testToolSet 建一个挂了真实 PG 的 ToolSet（as + ts + taskID + worker 齐全）。
func testToolSet(t *testing.T) (*ToolSet, *db.DB, int64) {
	t.Helper()
	dsn := os.Getenv("ARTEX_TEST_DSN")
	if dsn == "" {
		dsn = os.Getenv("ARTEX_PG_DSN")
	}
	if dsn == "" {
		t.Skip("无 DSN，跳过（这些用例验的是真实落库链路）")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("连库失败: %v", err)
	}
	t.Cleanup(func() { d.DB.Close() })

	var expID int64
	if err := d.DB.QueryRow(`INSERT INTO explorations (goal) VALUES ('蜜罐端到端测试') RETURNING id`).Scan(&expID); err != nil {
		t.Fatalf("建 exploration 失败: %v", err)
	}
	var taskID int64
	if err := d.DB.QueryRow(
		`INSERT INTO tasks (name, description, goal, status, exploration_id)
		 VALUES ('蜜罐端到端', '', '测 insert_assets 挂点', 'running', $1) RETURNING id`, expID).Scan(&taskID); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() {
		d.DB.Exec(`DELETE FROM assets WHERE $1 = ANY(task_ids)`, taskID)
		d.DB.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
		d.DB.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	ts := NewToolSet(d.Exploration(expID), "test-worker")
	ts.as = d.Assets()
	ts.cs = d.Companies()
	ts.taskID = taskID
	return ts, d, taskID
}

// TestInsertServiceTriggersHoneypot 是这轮移植的核心验证：
// 通过真实 insert_assets 工具登记一个带 Cowrie banner 的 service 资产，
// 断言 honeypot_score 被写成 0.99、证据里出现 cowrie 签名。
func TestInsertServiceTriggersHoneypot(t *testing.T) {
	ts, d, taskID := testToolSet(t)

	input := `{"assets":[{
		"type":"service",
		"ip":"203.0.113.201",
		"port":22,
		"service_name":"ssh",
		"banner":"SSH-2.0-OpenSSH_6.0p1 Debian-4+deb7u2"
	}]}`
	tool := ts.insertAssets()
	res, err := tool.Call(context.Background(), json.RawMessage(input), nil)
	if err != nil {
		t.Fatalf("工具调用失败: %v", err)
	}
	t.Logf("工具返回: %s", resultText(res))

	var assetID int64
	if err := d.DB.QueryRow(
		`SELECT id FROM assets WHERE $1 = ANY(task_ids) AND port = 22`, taskID).Scan(&assetID); err != nil {
		t.Fatalf("没找到落库的资产: %v", err)
	}
	var score float64
	var evidence string
	if err := d.DB.QueryRow(
		`SELECT honeypot_score, COALESCE(honeypot_evidence,'') FROM assets WHERE id=$1`, assetID).
		Scan(&score, &evidence); err != nil {
		t.Fatalf("回读失败: %v", err)
	}
	if score < 0.99 {
		t.Errorf("Cowrie banner 资产的 honeypot_score = %.2f，应 >= 0.99（挂点没接上？）", score)
	}
	if evidence == "" {
		t.Error("honeypot_evidence 为空 —— 分数写了但证据没写")
	}
	t.Logf("真实链路结果: asset #%d score=%.2f evidence=%s", assetID, score, evidence)
}

// TestInsertRealServiceNotFlagged 反向验证：一台正常的 nginx 不该被标成蜜罐。
// 这条是防「接了个会误报的层」——误报会让 planner 降级对真实目标的交互。
func TestInsertRealServiceNotFlagged(t *testing.T) {
	ts, d, taskID := testToolSet(t)

	input := `{"assets":[{
		"type":"service",
		"url":"http://203.0.113.202/",
		"page_title":"Welcome to nginx!",
		"banner":"nginx/1.24.0"
	}]}`
	tool := ts.insertAssets()
	if _, err := tool.Call(context.Background(), json.RawMessage(input), nil); err != nil {
		t.Fatalf("工具调用失败: %v", err)
	}

	var assetID int64
	if err := d.DB.QueryRow(`SELECT id FROM assets WHERE $1 = ANY(task_ids)`, taskID).Scan(&assetID); err != nil {
		t.Fatalf("没找到落库的资产: %v", err)
	}
	var score float64
	if err := d.DB.QueryRow(`SELECT honeypot_score FROM assets WHERE id=$1`, assetID).Scan(&score); err != nil {
		t.Fatalf("回读失败: %v", err)
	}
	if score > 0 {
		t.Errorf("正常 nginx 被标成蜜罐 score=%.2f —— 这层在误报", score)
	}
	t.Logf("正常 nginx: score=%.2f（0 = 无信号，正确）", score)
}

// resultText 从工具返回里取人类可读文本（不同 norma 版本字段名不同，做兼容）。
func resultText(res interface{}) string {
	b, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	return string(b)
}
