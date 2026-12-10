package config

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
	// 连接预算。0/省略 = 用缺省（12/36）。
	DBMaxConnsAPI    *int `json:"db_max_conns_api"`
	DBMaxConnsWorker *int `json:"db_max_conns_worker"`
}

// RuntimeOverride 是**运行期**改动（系统配置界面改的那几项）。
//
// 为什么要单独一层：RuntimePolicy 的语义是「进程启动时算一次」——它读环境变量
// 和 config.json，两者都是部署期的东西。而界面上的开关必须改完立刻生效，且
// 重启后还在，所以真实优先级是：
//
//	环境变量（部署锁定）  >  界面设置（存库，运行期可改）  >  config.json  >  内置默认
//
// 环境变量压在最上面是刻意的：容器里显式写死 ARTEX_CMD_CONCURRENCY=4 的运维，
// 不该被某个人在界面上改成 64。界面上这几项会显示为「由环境变量锁定、不可改」。
//
// 指针字段：nil = 界面没设置过这一项，继续走下面几层。
type RuntimeOverride struct {
	CmdConcurrency  *int
	CmdQueueLimit   *int
	BruteForceBlock *bool
	EndlessRun      *bool
	EndlessAllow    *bool
}

var (
	overrideMu  sync.RWMutex
	override    RuntimeOverride
	overrideSet bool
)

// SetRuntimeOverride 用界面存的值覆盖运行期开关。传零值结构体等于清空。
//
// 立即生效：RuntimePolicy/EndlessEffective 每次调用都读这里，所以下一轮
// 计划、下一条命令看到的就是新值，不需要重启进程。
func SetRuntimeOverride(o RuntimeOverride) {
	overrideMu.Lock()
	override = o
	overrideSet = true
	overrideMu.Unlock()
}

// RuntimeOverrideSnapshot 返回当前界面设置的那一层（nil 字段表示没设）。
func RuntimeOverrideSnapshot() RuntimeOverride {
	overrideMu.RLock()
	defer overrideMu.RUnlock()
	return override
}

// RuntimeEnvLocks 报告哪些项被环境变量钉住了（界面据此禁用输入）。
func RuntimeEnvLocks() map[string]bool {
	_, c := envInt("ARTEX_CMD_CONCURRENCY")
	_, q := envInt("ARTEX_CMD_QUEUE_LIMIT")
	_, b := envBool("ARTEX_BRUTE_FORCE_BLOCK")
	_, er := envBool("ARTEX_ENDLESS_RUN")
	_, ea := envBool("ARTEX_ENDLESS_ALLOW")
	return map[string]bool{
		"cmd_concurrency":   c,
		"cmd_queue_limit":   q,
		"brute_force_block": b,
		"endless_run":       er,
		"endless_allow":     ea,
	}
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
	envEndlessRun, hasEndlessRun := envBool("ARTEX_ENDLESS_RUN")
	envEndlessAllow, hasEndlessAllow := envBool("ARTEX_ENDLESS_ALLOW")
	envConc, hasConc := envInt("ARTEX_CMD_CONCURRENCY")
	envQueue, hasQueue := envInt("ARTEX_CMD_QUEUE_LIMIT")
	envBrute, hasBrute := envBool("ARTEX_BRUTE_FORCE_BLOCK")
	if hasEndlessRun {
		rt.EndlessRun = envEndlessRun
	}
	if hasEndlessAllow {
		rt.EndlessAllow = envEndlessAllow
	}
	if hasConc {
		rt.CmdConcurrency = envConc
	}
	if hasQueue {
		rt.CmdQueueLimit = envQueue
	}
	if hasBrute {
		rt.BruteForceBlock = envBrute
	}

	// 界面设置层：只覆盖「环境变量没钉住」的那些项。
	overrideMu.RLock()
	ov := override
	overrideMu.RUnlock()
	if !hasEndlessRun && ov.EndlessRun != nil {
		rt.EndlessRun = *ov.EndlessRun
	}
	if !hasEndlessAllow && ov.EndlessAllow != nil {
		rt.EndlessAllow = *ov.EndlessAllow
	}
	if !hasConc && ov.CmdConcurrency != nil {
		rt.CmdConcurrency = *ov.CmdConcurrency
	}
	if !hasQueue && ov.CmdQueueLimit != nil {
		rt.CmdQueueLimit = *ov.CmdQueueLimit
	}
	if !hasBrute && ov.BruteForceBlock != nil {
		rt.BruteForceBlock = *ov.BruteForceBlock
	}

	// 归一放在**环境变量覆盖之后**：env 是部署脚本写的，默认值常写成 0 表示「自动」。
	// 只在 cfg 分支里归一的话，ARTEX_CMD_CONCURRENCY=0 会一路带着字面 0 出函数，
	// 闸门 NewPolicy(0, ...) 就是「不限制」—— 一个只有告警、没有闸门的假开关。
	// 真实踩过：compose 里写了 ARTEX_CMD_CONCURRENCY=0，日志打成「并发=0」。
	if rt.CmdConcurrency <= 0 {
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

// ---------------------------------------------------------------------------
// 数据库连接预算
// ---------------------------------------------------------------------------

// DBMaxConnsAPI / DBMaxConnsWorker 的缺省值。
//
// 12/36 = 48，与拆分前的单池上限相同 —— 也就是说这个改动**不增加**连接总数，
// 只是把「谁用哪 12 条」定下来。这是刻意的：PostgreSQL 默认 max_connections=100，
// 两个池各给 48 就是 96，加上运维 psql、健康检查、可能并存的第二个实例，很容易
// 撞上 `FATAL: sorry, too many clients already` —— 那比「UI 慢」严重得多。
const (
	defaultDBMaxConnsAPI    = 12
	defaultDBMaxConnsWorker = 36
)

// DBBudget 是连接预算：API 与 worker 各自的上限。
type DBBudget struct {
	// API 只给 API/UI 请求用。这个池永远有余量，所以界面在 worker 打满时仍然响应。
	API int
	// Worker 给引擎、派发器、agent 工具调用用。它可以被打满 —— 打满只影响任务快慢。
	Worker int
}

// Total 是这条进程占用的连接上限。
func (b DBBudget) Total() int { return b.API + b.Worker }

// Split 表示是否真的拆成了两个池。Worker<=0 时退回单池（兼容旧配置）。
func (b DBBudget) Split() bool { return b.Worker > 0 }

// DBBudgetPolicy 解析连接预算，优先级：环境变量 > config.json 的 runtime 段 > 缺省。
//
// 向后兼容：老的 ARTEX_DB_MAX_CONNS 表示「单池总上限 T」，这里按 1:3 拆成
// API=ceil(T/4)、Worker=T-API，语义仍是「总共 T 条」。
func DBBudgetPolicy() DBBudget {
	f := Load().Runtime
	b := DBBudget{API: defaultDBMaxConnsAPI, Worker: defaultDBMaxConnsWorker}
	if f.DBMaxConnsAPI != nil && *f.DBMaxConnsAPI > 0 {
		b.API = *f.DBMaxConnsAPI
	}
	if f.DBMaxConnsWorker != nil && *f.DBMaxConnsWorker >= 0 {
		b.Worker = *f.DBMaxConnsWorker
	}

	// 老开关：整池上限。设了就以它为准重新分配，避免两个语义打架。
	if v, ok := envInt("ARTEX_DB_MAX_CONNS"); ok && v >= 8 {
		api := v / 4
		if api < 4 {
			api = 4
		}
		b.API, b.Worker = api, v-api
	}
	if v, ok := envInt("ARTEX_PG_MAX_CONNS_API"); ok && v > 0 {
		b.API = v
	}
	if v, ok := envInt("ARTEX_PG_MAX_CONNS_WORKER"); ok && v >= 0 {
		b.Worker = v
	}

	// 下限保护：API 至少 2 条（一条查询 + 一条事务），否则拆了等于没拆。
	if b.API < 2 {
		b.API = 2
	}
	return b
}
