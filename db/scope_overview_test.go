package db

import (
	"testing"
)

// ScopeOverview 是 planner 态势里的范围展示视图。这一组守三件事：
//  1. 企业行必须展开 —— 只显示「关联企业 X」等于没写，planner 不知道能打什么
//  2. auto 长出来的范围也要显示 —— planner 需要知道系统已替他放开了哪些网段
//  3. 单主机不带 /128 后缀 —— 展示的是机器，不是只含它自己的网段

func TestScopeOverviewExpandsCompanyAndKeepsAuto(t *testing.T) {
	d, as := testStore(t)
	taskID := insertTestTask(t, d)

	companyID, _, err := d.Companies().UpsertCompany("范围展示测试公司", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Companies().DeleteCompany(companyID) })

	inputs := []ScopeInput{
		{Kind: "domain", Value: "overview-demo.example"},
		{Kind: "ip", Value: "203.0.113.55"},
		{Kind: "cidr", Value: "198.51.100.0/24"},
		{Kind: "icp", Value: "京 ICP 备 999 号"},
		{Kind: "keyword", Value: "OverView Demo Co"},
	}
	if added, _, _, errs := d.Companies().AddScopeInputs(companyID, inputs, "test"); added != len(inputs) || len(errs) != 0 {
		t.Fatalf("加公司范围失败: added=%d errs=%v", added, errs)
	}

	// 走真实建任务路径写 company 行：企业建任务时只写一行 kind=company，
	// 不走 AddAgentScope（那条要求 value，是给 planner 手动加范围用的）。
	companyTask, err := d.CreateTaskWithOptions("范围展示测试", "看 company 展开", TaskCreateOptions{
		CompanyIDs: []int64{companyID},
	})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(companyTask.ID) })
	taskID = companyTask.ID // 用带 company 行的那个任务
	// 再补一条 auto 行到本测试的任务上，验证展示不过滤 source
	if _, err := as.AddAgentScope(taskID, "root_domain", "auto-seen.example", "", "auto"); err != nil {
		t.Fatalf("写 auto 范围失败: %v", err)
	}

	rows, err := as.ScopeOverview(taskID)
	if err != nil {
		t.Fatalf("ScopeOverview 失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应返回 2 行（company + auto），实际 %d 行: %+v", len(rows), rows)
	}

	var companyRow *ScopeOverviewRow
	var sawAuto bool
	for i := range rows {
		switch rows[i].Kind {
		case "company":
			companyRow = &rows[i]
		case "root_domain":
			if rows[i].Source == "auto" && rows[i].Value == "auto-seen.example" {
				sawAuto = true
			}
		}
	}
	if companyRow == nil {
		t.Fatal("company 行丢了")
	}
	if !sawAuto {
		t.Error("auto 来源的范围没显示 —— planner 会不知道系统已放开这个域")
	}
	if len(companyRow.CompanyScope) != len(inputs) {
		t.Fatalf("企业范围没展开全: got %d 条 %+v", len(companyRow.CompanyScope), companyRow.CompanyScope)
	}
	if len(companyRow.CompanyKeywords) != 1 || companyRow.CompanyKeywords[0] != "OverView Demo Co" {
		t.Errorf("关键词错（应保留原始大小写）: %v", companyRow.CompanyKeywords)
	}

	// 单主机不带前缀；真网段保留前缀
	for _, r := range companyRow.CompanyScope {
		switch r["kind"] {
		case "ip":
			if r["value"] != "203.0.113.55" {
				t.Errorf("单主机展示了前缀: %v（应为裸地址）", r["value"])
			}
		case "cidr":
			if r["value"] != "198.51.100.0/24" {
				t.Errorf("真网段的前缀被吃掉了: %v", r["value"])
			}
		}
	}
}

func TestScopeOverviewEmptyTask(t *testing.T) {
	d, as := testStore(t)
	taskID := insertTestTask(t, d)
	rows, err := as.ScopeOverview(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("无范围的任务应返回空，实际 %+v", rows)
	}
	// taskID=0 直接返回 nil，不打库
	if rows, err := as.ScopeOverview(0); err != nil || rows != nil {
		t.Errorf("taskID=0 应返回 (nil,nil)，实际 %v %v", rows, err)
	}
}
