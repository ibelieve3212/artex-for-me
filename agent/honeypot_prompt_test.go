package agent

import (
	"strings"
	"testing"
)

// 钉住处置纪律真的进了 planner 系统提示，且与 artifactSpec 同级（代码固定尾），
// 不会被 DB 里的正文覆盖。
func TestPlannerSystemHasHoneypotRules(t *testing.T) {
	got := plannerSystem("测目标", "/data", "/work")
	if !strings.Contains(got, "蜜罐处置纪律") {
		t.Error("planner 系统提示里没有蜜罐处置纪律")
	}
	for _, must := range []string{
		"不投递", "不爆破", "不利用", // 单信号降级
		"双信号", // 双信号才封锁
		"全阴性", // 无信号不等于非蜜罐
	} {
		if !strings.Contains(got, must) {
			t.Errorf("处置纪律缺少关键约束: %s", must)
		}
	}
	// 必须是尾部追加，紧跟在 artifactSpec 之后
	if !strings.HasSuffix(got, plannerHoneypotRules) {
		t.Error("蜜罐纪律不在系统提示末尾 —— 可能被其它段落挤掉或被覆盖")
	}
	t.Logf("planner 系统提示长度 %d，蜜罐纪律在第 %d 字节起",
		len(got), strings.Index(got, plannerHoneypotRules))
}
