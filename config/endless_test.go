package config

import "testing"

// boolp 造三态指针，省得每行都写局部变量。
func boolp(v bool) *bool { return &v }

// TestEndlessEffectivePrecedence 是这套开关的**唯一合约**：
//
//	全局熔断 EndlessAllow=false  >  任务级 EndlessRun  >  全局默认 EndlessRun
//
// 这张表就是设计文档。任何一条走偏，无休止运行就会变成「关不掉」或「打不开」。
func TestEndlessEffectivePrecedence(t *testing.T) {
	cases := []struct {
		name      string
		allow     string // 全局熔断："" 未设 / "1" 允许 / "0" 禁止
		globalDef string // 全局默认："" 未设 / "1" / "0"
		taskLevel *bool
		want      bool
		why       string
	}{
		// 熔断开：一切归零，任务级说开也不行
		{"熔断开-任务说开", "0", "1", boolp(true), false, "运维刹车不能被任务否决"},
		{"熔断开-任务未表态", "0", "1", nil, false, "熔断压过全局默认"},

		// 熔断开 + 任务显式 false：保持 false
		{"熔断开-任务说关", "0", "0", boolp(false), false, "本来就关"},

		// 熔断闭（默认），任务级三态
		{"熔断闭-任务说开", "1", "0", boolp(true), true, "任务级压过全局默认"},
		{"熔断闭-任务说关", "1", "1", boolp(false), false, "任务级能关掉全局默认的开"},
		{"熔断闭-未表态跟随默认开", "1", "1", nil, true, "nil 跟随全局默认"},
		{"熔断闭-未表态跟随默认关", "1", "0", nil, false, "nil 跟随全局默认"},

		// 什么都不设：全关（保守默认）
		{"全未设", "", "", nil, false, "缺省必须是不收尾才安全"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			writeCfg(t, `{}`)
			if c.allow != "" {
				t.Setenv("ARTEX_ENDLESS_ALLOW", c.allow)
			}
			if c.globalDef != "" {
				t.Setenv("ARTEX_ENDLESS_RUN", c.globalDef)
			}
			if got := EndlessEffective(c.taskLevel); got != c.want {
				t.Fatalf("%s: want %v got %v", c.why, c.want, got)
			}
		})
	}
}

// TestEndlessAllowFromFile 验证熔断也能从配置文件设，不必只靠环境变量。
func TestEndlessAllowFromFile(t *testing.T) {
	writeCfg(t, `{"runtime":{"endless_run":true,"endless_allow":false}}`)
	if EndlessEffective(nil) {
		t.Fatal("配置文件里的 endless_allow=false 必须生效")
	}
	if EndlessEffective(boolp(true)) {
		t.Fatal("熔断对任务级同样生效")
	}
}

// TestEndlessDefaultOn 验证 endless_allow 缺省是 true（不拦），
// 否则「用户什么都没配」时无休止运行会静默失效。
func TestEndlessDefaultOn(t *testing.T) {
	writeCfg(t, `{}`)
	if !RuntimePolicy().EndlessAllow {
		t.Fatal("endless_allow 缺省应为 true")
	}
}
