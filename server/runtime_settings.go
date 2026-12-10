package server

import (
	"log"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
)

// 运行期风控/并发开关的存库键。
//
// 为什么存库而不是只靠 config.json：这几项是「跑起来之后才想改」的东西
// （并发调小、爆破拦截临时关、无休止运行默认值），改 config.json 要进容器；
// 存库 + 界面改完即时生效，才算真的能用。
//
// 优先级仍然是 环境变量 > 这里 > config.json > 内置默认：容器里显式写死
// ARTEX_CMD_CONCURRENCY 的部署，不该被界面上随手改掉。
const (
	settingCmdConcurrency  = "runtime_cmd_concurrency"
	settingCmdQueueLimit   = "runtime_cmd_queue_limit"
	settingBruteForceBlock = "runtime_brute_force_block"
	settingEndlessRun      = "runtime_endless_run"
	settingEndlessAllow    = "runtime_endless_allow"
)

// RuntimePatch 是界面提交的运行期改动。nil = 这一项没提交，保持不变。
type RuntimePatch struct {
	CmdConcurrency  *int
	CmdQueueLimit   *int
	BruteForceBlock *bool
	EndlessRun      *bool
	EndlessAllow    *bool
}

// applyStoredRuntime 把库里的运行期开关装回进程，并同步到闸门。
//
// 调用时机有两个：进程启动（NewManager 末尾）和界面保存后。两处都走这一个
// 函数，避免「启动读一套、保存读另一套」的分叉。
func applyStoredRuntime(pg *db.DB, lane *guard.Policy) config.Runtime {
	if pg == nil {
		return config.RuntimePolicy()
	}
	var ov config.RuntimeOverride

	if v, ok, err := pg.GetSetting(settingCmdConcurrency); err == nil && ok {
		if n, cerr := strconv.Atoi(strings.TrimSpace(v)); cerr == nil {
			ov.CmdConcurrency = &n
		}
	}
	if v, ok, err := pg.GetSetting(settingCmdQueueLimit); err == nil && ok {
		if n, cerr := strconv.Atoi(strings.TrimSpace(v)); cerr == nil {
			ov.CmdQueueLimit = &n
		}
	}
	readBool := func(key string, dst **bool) {
		if v, ok, err := pg.GetSetting(key); err == nil && ok {
			switch strings.TrimSpace(v) {
			case "1", "true":
				b := true
				*dst = &b
			case "0", "false":
				b := false
				*dst = &b
			}
		}
	}
	readBool(settingBruteForceBlock, &ov.BruteForceBlock)
	readBool(settingEndlessRun, &ov.EndlessRun)
	readBool(settingEndlessAllow, &ov.EndlessAllow)

	config.SetRuntimeOverride(ov)
	rt := config.RuntimePolicy()

	locks := config.RuntimeEnvLocks()
	if lane != nil {
		lane.SetMax(rt.CmdConcurrency)
		lane.SetQueueCap(rt.CmdQueueLimit)
		lane.SetBruteForceBlock(rt.BruteForceBlock)
	}
	log.Printf("[guard] 全局命令闸门：并发=%d(%s) 排队=%s 爆破拦截=%s 无休止默认=%s 熔断=%s",
		rt.CmdConcurrency, sourceText("cmd_concurrency", locks),
		queueCapText(rt.CmdQueueLimit), onOffText(rt.BruteForceBlock),
		onOffText(rt.EndlessRun), allowText(rt.EndlessAllow))
	return rt
}

// persistRuntimePatch 把界面提交的改动写库（只写提交了的字段）。
func persistRuntimePatch(pg *db.DB, p RuntimePatch) error {
	if pg == nil {
		return nil
	}
	if p.CmdConcurrency != nil {
		if err := pg.SetSetting(settingCmdConcurrency, strconv.Itoa(*p.CmdConcurrency)); err != nil {
			return err
		}
	}
	if p.CmdQueueLimit != nil {
		if err := pg.SetSetting(settingCmdQueueLimit, strconv.Itoa(*p.CmdQueueLimit)); err != nil {
			return err
		}
	}
	if p.BruteForceBlock != nil {
		if err := pg.SetBool(settingBruteForceBlock, *p.BruteForceBlock); err != nil {
			return err
		}
	}
	if p.EndlessRun != nil {
		if err := pg.SetBool(settingEndlessRun, *p.EndlessRun); err != nil {
			return err
		}
	}
	if p.EndlessAllow != nil {
		if err := pg.SetBool(settingEndlessAllow, *p.EndlessAllow); err != nil {
			return err
		}
	}
	return nil
}

// sourceText 标出这一项的最终来源，界面据此提示「由环境变量锁定」。
func sourceText(key string, locks map[string]bool) string {
	if locks[key] {
		return "环境变量"
	}
	return "可改"
}

// allowText 是熔断的文案。它和普通开关的语义相反，写清楚避免误读：
// 「熔断关」= 所有任务按有限预算跑。
func allowText(on bool) string {
	if on {
		return "未熔断"
	}
	return "已熔断(全局限时)"
}
