package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeCfg 把一个 config.json 写进临时目录并让 Load() 指向它。
// 用 ARTEX_CONFIG 环境变量指定路径，避免依赖 BaseDir()/CWD —— 测试在 Windows
// 和容器里跑，BaseDir 的行为不一样。
func writeCfg(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	t.Setenv("ARTEX_CONFIG", p)
	// 清掉可能污染用例的环境变量
	for _, k := range []string{"ARTEX_ENDLESS_RUN", "ARTEX_CMD_CONCURRENCY", "ARTEX_CMD_QUEUE_LIMIT", "ARTEX_BRUTE_FORCE_BLOCK"} {
		t.Setenv(k, "")
	}
}

// TestRuntimeDefaults 验证缺省值：无休止回落关、并发=CPU×2、排队不限、
// 爆破拦截**默认开**（这一条最容易写错：bool 的零值是 false，用 bool 字段会
// 得到一个静默的「关」，等于这个保护从来没生效过）。
func TestRuntimeDefaults(t *testing.T) {
	writeCfg(t, `{}`)
	rt := RuntimePolicy()
	if rt.EndlessRun {
		t.Error("endless_run 默认应为 false")
	}
	if want := autoConcurrency(); rt.CmdConcurrency != want {
		t.Errorf("cmd_concurrency 默认应为 %d（CPU×2），实际 %d", want, rt.CmdConcurrency)
	}
	if rt.CmdQueueLimit != 0 {
		t.Errorf("cmd_queue_limit 默认应为 0（不限），实际 %d", rt.CmdQueueLimit)
	}
	if !rt.BruteForceBlock {
		t.Error("brute_force_block 默认必须为 true")
	}
}

// TestRuntimeFromFile 验证配置文件里的 runtime 段生效，且 false 能被区分出来。
func TestRuntimeFromFile(t *testing.T) {
	writeCfg(t, `{"runtime":{"endless_run":true,"cmd_concurrency":7,"cmd_queue_limit":3,"brute_force_block":false}}`)
	rt := RuntimePolicy()
	if !rt.EndlessRun {
		t.Error("endless_run 应为 true")
	}
	if rt.CmdConcurrency != 7 {
		t.Errorf("cmd_concurrency 应为 7，实际 %d", rt.CmdConcurrency)
	}
	if rt.CmdQueueLimit != 3 {
		t.Errorf("cmd_queue_limit 应为 3，实际 %d", rt.CmdQueueLimit)
	}
	if rt.BruteForceBlock {
		t.Error("brute_force_block 显式 false 应当生效")
	}
}

// TestRuntimeEnvOverridesFile 验证环境变量优先于配置文件（容器部署按机器规格覆盖）。
func TestRuntimeEnvOverridesFile(t *testing.T) {
	writeCfg(t, `{"runtime":{"endless_run":true,"cmd_concurrency":7,"brute_force_block":false}}`)
	t.Setenv("ARTEX_ENDLESS_RUN", "0")
	t.Setenv("ARTEX_CMD_CONCURRENCY", "12")
	t.Setenv("ARTEX_BRUTE_FORCE_BLOCK", "1")

	rt := RuntimePolicy()
	if rt.EndlessRun {
		t.Error("环境变量 ARTEX_ENDLESS_RUN=0 应覆盖文件里的 true")
	}
	if rt.CmdConcurrency != 12 {
		t.Errorf("环境变量应覆盖为 12，实际 %d", rt.CmdConcurrency)
	}
	if !rt.BruteForceBlock {
		t.Error("环境变量 ARTEX_BRUTE_FORCE_BLOCK=1 应覆盖文件里的 false")
	}
}

// TestRuntimeNegativeSanitized 验证非法值不会产生诡异行为：负数并发回落到自动，
// 负排队回落到不限。
func TestRuntimeNegativeSanitized(t *testing.T) {
	writeCfg(t, `{"runtime":{"cmd_concurrency":-5,"cmd_queue_limit":-2}}`)
	rt := RuntimePolicy()
	if rt.CmdConcurrency != autoConcurrency() {
		t.Errorf("负数并发应回落为自动 %d，实际 %d", autoConcurrency(), rt.CmdConcurrency)
	}
	if rt.CmdQueueLimit != 0 {
		t.Errorf("负数排队应回落为 0，实际 %d", rt.CmdQueueLimit)
	}
}

// TestRuntimeZeroConcurrencyMeansAuto 回归：环境变量写 0（部署脚本的默认值）
// 必须被当成「自动 CPU×2」，而不是字面 0。
//
// 字面 0 会一路传到 guard.NewPolicy(0, ...)，那里的语义是「不限制」—— 于是
// 界面上显示 `cmd_concurrency = 0`、日志打「并发=0」，闸门根本没装，只有一行
// 告警看起来像装上了。这个 bug 是部署到 VM 后才由验收脚本抓到的。
func TestRuntimeZeroConcurrencyMeansAuto(t *testing.T) {
	writeCfg(t, `{}`)
	t.Setenv("ARTEX_CMD_CONCURRENCY", "0")
	rt := RuntimePolicy()
	if rt.CmdConcurrency != autoConcurrency() {
		t.Fatalf("env=0 应归一为自动 %d，实际 %d", autoConcurrency(), rt.CmdConcurrency)
	}
	if rt.CmdConcurrency <= 0 {
		t.Fatal("并发上限绝不能是 0（那就是不限制）")
	}
}

// TestRuntimeOverridePrecedence 验证四层优先级：
// 环境变量 > 界面覆盖(SetRuntimeOverride) > config.json > 内置默认。
func TestRuntimeOverridePrecedence(t *testing.T) {
	t.Cleanup(func() { SetRuntimeOverride(RuntimeOverride{}) })
	writeCfg(t, `{"runtime":{"cmd_concurrency":4,"cmd_queue_limit":10,"brute_force_block":true,"endless_run":false,"endless_allow":true}}`)

	// 1. 界面覆盖压过 config.json
	conc, queue := 16, 25
	bf, er, ea := false, true, false
	SetRuntimeOverride(RuntimeOverride{
		CmdConcurrency:  &conc,
		CmdQueueLimit:   &queue,
		BruteForceBlock: &bf,
		EndlessRun:      &er,
		EndlessAllow:    &ea,
	})
	rt := RuntimePolicy()
	if rt.CmdConcurrency != 16 || rt.CmdQueueLimit != 25 || rt.BruteForceBlock != false || rt.EndlessRun != true || rt.EndlessAllow != false {
		t.Fatalf("界面覆盖应压过 config.json，实际 %+v", rt)
	}
	if EndlessEffective(nil) != false {
		t.Fatal("界面覆盖 endless_allow=false 应立刻熔断 EndlessEffective")
	}

	// 2. 环境变量压过界面覆盖，且 RuntimeEnvLocks 精确报出被锁的项
	t.Setenv("ARTEX_CMD_CONCURRENCY", "6")
	t.Setenv("ARTEX_BRUTE_FORCE_BLOCK", "1")
	rt2 := RuntimePolicy()
	if rt2.CmdConcurrency != 6 {
		t.Fatalf("环境变量应压过界面覆盖 cmd_concurrency=16，实际 %d", rt2.CmdConcurrency)
	}
	if !rt2.BruteForceBlock {
		t.Fatal("环境变量应压过界面覆盖 brute_force_block=false")
	}
	if rt2.CmdQueueLimit != 25 || !rt2.EndlessRun {
		t.Fatalf("未被环境变量锁定的项应保留界面覆盖，实际 %+v", rt2)
	}
	locks := RuntimeEnvLocks()
	if !locks["cmd_concurrency"] || !locks["brute_force_block"] || locks["cmd_queue_limit"] || locks["endless_run"] || locks["endless_allow"] {
		t.Fatalf("RuntimeEnvLocks 不匹配: %+v", locks)
	}

	// 3. 界面填 0 同样归一为自动 CPU×2
	zero := 0
	t.Setenv("ARTEX_CMD_CONCURRENCY", "")
	SetRuntimeOverride(RuntimeOverride{CmdConcurrency: &zero})
	if got := RuntimePolicy().CmdConcurrency; got != autoConcurrency() {
		t.Fatalf("界面写 cmd_concurrency=0 应归一为自动 %d，实际 %d", autoConcurrency(), got)
	}
}
