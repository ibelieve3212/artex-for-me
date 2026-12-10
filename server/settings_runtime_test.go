package server

import (
	"os"
	"regexp"
	"testing"
)

// TestSettingsPayloadRuntimeKeysInSource 锁住 settingsPayload 的字面量里
// 那六个运行期键真的写进去了。
//
// 为什么是源码级断言而不是跑 settingsPayload()：那需要真 PG，Windows 开发机
// 没有（./server/ 的既有红就是这个原因），CI 也只构建镜像不跑测试 —— 那就是
// 一个永远绿不了、也永远抓不到东西的测试。
//
// 这个失败形态是具体发生过的：键是用脚本 patch 进 map 字面量的，gofmt 会把
// 冒号对齐；再用旧缩进的字符串去 replace 就静默失配（str.replace 不报错），
// 键根本没进 map，接口回 null，UI 当「没这个字段」静默忽略。线上完全看不出来。
func TestSettingsPayloadRuntimeKeysInSource(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("读不到 server.go: %v", err)
	}
	body := string(src)

	for _, key := range []string{
		"endless_run",
		"endless_allow",
		"cmd_concurrency",
		"cmd_queue_limit",
		"brute_force_block",
		"runtime_env_locked",
		"cmd_lane",
		"db_pools",
	} {
		// 必须是「map 字面量里的键」形态：行首缩进 + 引号 + 冒号。
		// 只匹配前缀，不匹配后面的对齐空格 —— 对齐由 gofmt 决定，会变。
		re := regexp.MustCompile(`(?m)^\s*"` + regexp.QuoteMeta(key) + `":`)
		if !re.MatchString(body) {
			t.Errorf("settingsPayload 的字面量里没有键 %q —— 接口会回 null，UI 静默忽略", key)
		}
	}
}
