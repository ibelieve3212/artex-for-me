package config

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// Runtime 是运行期风控/并发开关，对应 config.json 的 runtime 段。
//
// 为什么放在配置文件而不是只放 UI：这三项决定「机器会不会被打死」，属于部署
// 级参数，必须在容器起跑时就生效（UI 设置存在库里，DB 没连上时读不到）。
// 环境变量优先级最高，方便 docker-compose 里按机器规格覆盖。
type Runtime struct {
	// EndlessRun 无休止运行：任务永不自动收官。
	//
	// 开启后：任务级超时不再生效（不盖 first_run 的 deadline），停滞检测只作
	// 提示不促成收尾。只有人工停止才结束。适合「长时间挂着挖」的场景，代价是
	// 一个跑偏的任务会一直烧 token。
	EndlessRun bool `json:"endless_run"`

	// CmdConcurrency 全局并发执行命令上限。
	//
	// 0 = 自动：CPU 核数 ×2（I/O 型探测的常见甜点；纯 CPU 任务请显式设成核数）。
	// 这是**跨 agent 的全局闸门**：N 个 worker 同时跑，真正同时在执行的 shell
	// 命令不超过这个数，超出的排队。它保护的是目标侧和本机进程表，不是单个任务。
	CmdConcurrency int `json:"cmd_concurrency"`

	// CmdQueueLimit 排队上限。
	//
	// 0 = 不限（排队不设上限，只是慢慢排）。非 0 时，排队数达到上限后新命令
	// 直接失败并回报「排队已满」——比无限排队好：无限排队会让 agent 以为命令
	// 在跑，实际等了几十分钟，任务看起来像卡死。
	CmdQueueLimit int `json:"cmd_queue_limit"`

	// EndlessAllow 是无休止运行的**熔断**（最高优先级）。
	//
	// false 时，无论任务自己怎么设、全局默认怎么设，所有任务都按有限预算跑。
	// 这是给运维的刹车：LLM 欠费、磁盘快满、目标方投诉时一键收口。
	// 默认 true（不拦），因为它只在出事时用，不能默认把功能关死。
	EndlessAllow bool `json:"endless_allow"`

	// BruteForceBlock 暴力破解拦截。
	//
	// 默认开（配置文件缺省、环境变量未设时都是开）。开启后拦截口令/目录/本地
	// 循环解密等暴力手段（hydra / medusa / ncrack / ffuf / gobuster / dirb /
	// 大范围 for 循环…），少量样本尝试（≤ BruteSampleAllow 次）仍然放行，
	// 因为验证一个凭据是否有效本来就需要几次尝试。
	BruteForceBlock bool `json:"brute_force_block"`
}

// BruteSampleAllow 是「少量样本」的阈值：尝试次数不超过它就不算爆破。
// 5 次足够验证「这个口令对不对」，又远低于任何有意义的爆破规模。
const BruteSampleAllow = 5

// runtimeFile 是配置文件里的原始形状。指针类型用于区分「没写」和「写了 false」：
// brute_force_block 缺省必须是 true，用 bool 会得到一个静默的 false。
type runtimeFile struct {
	EndlessRun      *bool `json:"endless_run"`
	EndlessAllow    *bool `json:"endless_allow"`
	CmdConcurrency  *int  `json:"cmd_concurrency"`
	CmdQueueLimit   *int  `json:"cmd_queue_limit"`
	BruteForceBlock *bool `json:"brute_force_block"`
}

// RuntimePolicy 解析最终生效的运行期开关，优先级：
//
//	环境变量 > config.json 的 runtime 段 > 内置默认
//
// 内置默认：无休止运行关、并发=CPU×2、排队不限、暴力破解拦截开。
func RuntimePolicy() Runtime {
	f := Load().Runtime
	rt := Runtime{
		EndlessRun:      false,
		EndlessAllow:    true,
		CmdConcurrency:  autoConcurrency(),
		CmdQueueLimit:   0,
		BruteForceBlock: true, // 缺省开：拦截是保守方向，误拦只损失一次调用
	}
	if f.EndlessRun != nil {
		rt.EndlessRun = *f.EndlessRun
	}
	if f.EndlessAllow != nil {
		rt.EndlessAllow = *f.EndlessAllow
	}
	if f.CmdConcurrency != nil {
		rt.CmdConcurrency = *f.CmdConcurrency
	}
	if f.CmdQueueLimit != nil {
		rt.CmdQueueLimit = *f.CmdQueueLimit
	}
	if f.BruteForceBlock != nil {
		rt.BruteForceBlock = *f.BruteForceBlock
	}

	// 环境变量覆盖（容器部署按机器规格调，不用改文件）。
	if v, ok := envBool("ARTEX_ENDLESS_RUN"); ok {
		rt.EndlessRun = v
	}
	if v, ok := envBool("ARTEX_ENDLESS_ALLOW"); ok {
		rt.EndlessAllow = v
	}
	if v, ok := envInt("ARTEX_CMD_CONCURRENCY"); ok {
		rt.CmdConcurrency = v
	}
	if v, ok := envInt("ARTEX_CMD_QUEUE_LIMIT"); ok {
		rt.CmdQueueLimit = v
	}
	if v, ok := envBool("ARTEX_BRUTE_FORCE_BLOCK"); ok {
		rt.BruteForceBlock = v
	}

	// 负数没有意义，按「不限/自动」处理，避免有人写 -1 得到诡异行为。
	if rt.CmdConcurrency < 0 {
		rt.CmdConcurrency = autoConcurrency()
	}
	if rt.CmdQueueLimit < 0 {
		rt.CmdQueueLimit = 0
	}
	return rt
}

// EndlessEffective 判定「某个任务」最终是否无休止运行，优先级：
//
//	全局熔断 EndlessAllow=false  >  任务级 EndlessRun（三态，nil=跟随默认）  >  全局默认 EndlessRun
//
// 熔断压过一切：运维刹车不能被任务自己的设置否决。
func EndlessEffective(taskLevel *bool) bool {
	rt := RuntimePolicy()
	if !rt.EndlessAllow {
		return false
	}
	if taskLevel != nil {
		return *taskLevel
	}
	return rt.EndlessRun
}

// autoConcurrency 是 CmdConcurrency=0 时的取值：CPU 核数 ×2。
func autoConcurrency() int {
	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	return n * 2
}

func envBool(key string) (bool, bool) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false, false
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on", "enable", "enabled":
		return true, true
	case "0", "false", "no", "off", "disable", "disabled":
		return false, true
	}
	return false, false
}

func envInt(key string) (int, bool) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}
