package db

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// PostgreSQL 运行期调优 + 共享内存自检。
//
// 起因是一次真实故障：
//
//	ERROR: could not resize shared memory segment "/PostgreSQL.2366552620"
//	       to 67298784 bytes: No space left on device
//
// 报错发生在 VACUUM (VERBOSE, ANALYZE)，看起来像磁盘满了，实际是容器的
// /dev/shm 只有默认 64MB，而 shared_buffers=320MB 时并行 vacuum worker 要
// 按 shared_buffers 的比例申请共享内存段，64MB 装不下。
//
// 这个故障有两个坏处：报错文字指向磁盘（把人带偏），而且它不在代码里 ——
// 参数只活在某个库目录的 postgresql.auto.conf，换个卷、换台机器就回到默认，
// 于是同一个错误再出现一次，再从零查一遍。
//
// 所以这里做两件事：
//
//  1. CheckSharedMemory：算 shared_buffers 需要多少 /dev/shm，并把检查方法
//     和现成的修法写进日志。**只在 PG 与本进程同机时才断言**——PG 在别的
//     容器/主机时，本进程的 /dev/shm 与它无关，那时候乱报只会制造噪音。
//
//  2. ApplyRuntimeTuning：把这个负载实测过的参数用 ALTER DATABASE SET 落到
//     当前库上。这些都支持运行期生效（新连接立即拿到），不需要重启，也不需要
//     有人记得去改配置文件。已经等于目标值的跳过，所以是幂等的。
//
// 想自己调参的部署设 ARTEX_PG_NO_TUNING=1 关掉第 2 步；第 1 步的自检不受影响。

// pgTuning 是一条「这个负载实测需要」的 PostgreSQL 参数。
//
// 只收不需要重启的参数。shared_buffers / max_connections 这类必须重启的
// 不在这里 —— 代码悄悄改一个要重启才生效的值，只会让人以为改了却没生效。
type pgTuning struct {
	name  string
	value string // 目标值，原样写进 ALTER DATABASE ... SET
	why   string
}

// runtimeTunings 的值来自本负载的压测结论：
// 4 核 / 3.9GB / PG16，activity 61 万行、llm_usage 27 万行。
var runtimeTunings = []pgTuning{
	{
		name: "work_mem", value: "16MB",
		why: "排序/哈希默认 4MB，activity 分页排序会落盘；16MB 后 planning 15.7ms→4.06ms",
	},
	{
		name: "maintenance_work_mem", value: "128MB",
		why: "VACUUM/建索引的速度上限，默认 64MB 在 800MB 的表上明显偏慢",
	},
	{
		name: "effective_cache_size", value: "768MB",
		why: "机器只有 3.9GB，老配置写的 4GB 是超配，会让规划器以为缓存无限大",
	},
	{
		name: "random_page_cost", value: "1.1",
		why: "SSD 上顺序/随机代价接近，默认 4 会让规划器避开索引去全表扫",
	},
	{
		name: "effective_io_concurrency", value: "200",
		why: "SSD 能并发，默认 1 等于每次只发一个 IO",
	},
	{
		name: "wal_compression", value: "on",
		why: "省 WAL 带宽与空间，代价是少量 CPU，这台机器 CPU 不是瓶颈",
	},
	{
		name: "default_statistics_target", value: "200",
		why: "默认 100 对 activity 这种宽表 + 长尾分布统计不够，规划常选错",
	},
}

// instanceTunings 是「SIGHUP 级」参数：它们不接受 ALTER DATABASE SET
// （实跑报 ERROR: parameter ... cannot be changed now, SQLSTATE 55P02），
// 只能走 ALTER SYSTEM 写 postgresql.auto.conf 再 pg_reload_conf()。
//
// ALTER SYSTEM 需要超级用户。部署里库用户不是超级用户时会失败 ——
// 那就只记一条日志说明手工改法，不影响启动，也不影响其它调优项。
var instanceTunings = []pgTuning{
	{
		name: "autovacuum_vacuum_scale_factor", value: "0.05",
		why: "默认 0.2 在 61 万行的表上要等 12 万行死元组才触发，太晚",
	},
	{
		name: "autovacuum_analyze_scale_factor", value: "0.02",
		why: "同上，统计信息晚一步，规划就错一步",
	},
}

// ApplyRuntimeTuning 把 runtimeTunings 落到当前库上。幂等，失败只记日志。
//
// 用 ALTER DATABASE <当前库> SET 而不是 ALTER SYSTEM：
//   - ALTER DATABASE 只需要库的 owner 权限，不要求超级用户；
//   - ALTER SYSTEM 写的是整个实例，多库共用时会影响别的库。
//
// 生效时机：新连接。连接池里的老连接保持旧值直到被替换 —— 这是 PG 的语义，
// 不是 bug，所以日志里说清楚，免得有人以为没生效。
func (d *DB) ApplyRuntimeTuning(ctx context.Context) {
	if os.Getenv("ARTEX_PG_NO_TUNING") == "1" {
		log.Printf("[pg] 已按 ARTEX_PG_NO_TUNING=1 跳过运行期调优")
		return
	}

	var dbName string
	if err := d.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		log.Printf("[pg] 读取当前库名失败，跳过调优: %v", err)
		return
	}

	changed := 0
	for _, t := range runtimeTunings {
		if ctx.Err() != nil {
			return
		}
		cur, unit, err := d.pgSetting(ctx, t.name)
		if err != nil {
			// 参数名写错或被裁剪过的 PG 不认，跳过这一条，不影响其它条。
			log.Printf("[pg] 读 %s 失败，跳过: %v", t.name, err)
			continue
		}
		// 按 pg_settings.unit 归一化后再比。裸数字的单位不是固定的：
		//   work_mem              单位 kB   → "16384" 就是 16MB
		//   effective_cache_size  单位 8kB  → "98304" 是 98304*8kB = 768MB
		// 不按 unit 解释就会把「同一个值」看成「不同值」，每次启动都白写一遍。
		if pgSameSetting(cur, unit, t.value) {
			continue
		}
		// 参数名来自上面的常量表，不是外部输入；仍然用 %q 保证标识符安全。
		if _, err := d.ExecContext(ctx, fmt.Sprintf(`ALTER DATABASE %q SET %s = %s`,
			dbName, t.name, quotePgLiteral(t.value))); err != nil {
			log.Printf("[pg] 设置 %s=%s 失败（可能需要 owner 权限）: %v", t.name, t.value, err)
			continue
		}
		log.Printf("[pg] 调优 %s: %s%s -> %s（%s；新连接生效）",
			t.name, cur, unitSuffix(unit), t.value, t.why)
		changed++
	}
	if changed == 0 {
		log.Printf("[pg] 运行期调优已是最优值，无需改动")
	} else {
		log.Printf("[pg] 运行期调优完成：%d 项已落到库 %s，新连接生效", changed, dbName)
	}

	d.applyInstanceTuning(ctx)
}

// applyInstanceTuning 处理 SIGHUP 级参数：ALTER SYSTEM + pg_reload_conf。
// 失败（非超级用户）只记一条日志，不刷屏。
func (d *DB) applyInstanceTuning(ctx context.Context) {
	set := 0
	for _, t := range instanceTunings {
		if ctx.Err() != nil {
			return
		}
		cur, unit, err := d.pgSetting(ctx, t.name)
		if err != nil {
			continue
		}
		if pgSameSetting(cur, unit, t.value) {
			continue
		}
		if _, err := d.ExecContext(ctx, fmt.Sprintf(`ALTER SYSTEM SET %s = %s`,
			t.name, quotePgLiteral(t.value))); err != nil {
			log.Printf("[pg] 设置 %s=%s 需要超级用户（ALTER SYSTEM），跳过: %v", t.name, t.value, err)
			log.Printf("[pg]   手工改法：在 postgresql.conf 里写 %s = %s 后 SELECT pg_reload_conf();", t.name, t.value)
			continue
		}
		log.Printf("[pg] 实例调优 %s: %s%s -> %s（%s）", t.name, cur, unitSuffix(unit), t.value, t.why)
		set++
	}
	if set == 0 {
		return
	}
	// ALTER SYSTEM 只写文件，要 reload 才生效。
	if _, err := d.ExecContext(ctx, `SELECT pg_reload_conf()`); err != nil {
		log.Printf("[pg] pg_reload_conf() 失败，重启后生效: %v", err)
		return
	}
	log.Printf("[pg] 实例调优完成：%d 项已写入并 reload", set)
}

// CheckSharedMemory 算 shared_buffers 需要多大的 /dev/shm，并给出检查/修复方法。
//
// 触发条件用 2×shared_buffers：并行 vacuum/查询的共享内存段（DSM）是按
// shared_buffers 的比例申请的，实测 320MB 的 shared_buffers 在 64MB 的
// /dev/shm 上 100% 失败，留一倍余量才不会在并发上来时才炸。
//
// 归属判断是关键：本进程的 /dev/shm 只在 PG 与本进程同一台机器/容器里才代表
// PG 的情况。PG 在另一个容器（compose 里的 postgres 服务）时，看到的是本进程
// 自己的 64MB，与 PG 无关 —— 那种情况只报一行信息，不冒充故障。
func (d *DB) CheckSharedMemory(ctx context.Context) {
	sbRaw, unit, err := d.pgSetting(ctx, "shared_buffers")
	if err != nil {
		return
	}
	sb, ok := parsePgValue(sbRaw, unit)
	if !ok || sb <= 0 {
		return
	}
	need := int64(sb * 2)

	// dynamic_shared_memory_type 决定共享内存段放在哪：
	//   posix → /dev/shm（本检查针对这种）
	//   sysv / mmap / windows → 别的资源，shm 大小无关
	dst, _, _ := d.pgSetting(ctx, "dynamic_shared_memory_type")
	if dst != "" && dst != "posix" {
		log.Printf("[pg] dynamic_shared_memory_type=%s，不使用 /dev/shm，跳过共享内存检查", dst)
		return
	}

	local := d.pgIsLocal()
	total, hasShm := shmTotalBytes("/dev/shm")
	switch {
	case !hasShm:
		return
	case local && total < need:
		// 同一台机器，本进程看到的 /dev/shm 就是 PG 看到的。
		log.Printf("[pg] ⚠ /dev/shm=%s 小于 shared_buffers(%s) 的两倍 %s",
			humanBytes(total), humanBytes(int64(sb)), humanBytes(need))
		log.Printf("[pg] ⚠ 这会让并行 VACUUM / 并行查询报：")
		log.Printf("[pg] ⚠   could not resize shared memory segment ... No space left on device")
		log.Printf("[pg] ⚠ 报错说 No space left 但磁盘没满 —— 缺的是共享内存，不是磁盘。")
		log.Printf("[pg] ⚠ 修法（容器）：docker-compose.yml 的 postgres 服务加 shm_size: 512m")
		log.Printf("[pg] ⚠ 本程序不自动改它：shared_buffers 要改必须重启实例，是运维决定。")
	case local:
		log.Printf("[pg] /dev/shm=%s, shared_buffers=%s → 余量充足（需 %s）",
			humanBytes(total), humanBytes(int64(sb)), humanBytes(need))
	default:
		// PG 在别的容器/主机：本进程的 /dev/shm 不能代表它，只报事实和检查方法。
		log.Printf("[pg] shared_buffers=%s → PG 侧 /dev/shm 需 ≥ %s。PG 不在本机（DSN host=%s），本进程的 /dev/shm=%s 与它无关；检查：docker exec <pg容器> df -h /dev/shm",
			humanBytes(int64(sb)), humanBytes(need), d.pgHost(), humanBytes(total))
	}
}

// pgSetting 读当前生效值与其单位（pg_settings.unit）。
// setting 是归一化后的裸数字，单位在 unit 里 —— 两样必须一起用。
func (d *DB) pgSetting(ctx context.Context, name string) (setting, unit string, err error) {
	err = d.QueryRowContext(ctx,
		`SELECT setting, COALESCE(unit,'') FROM pg_settings WHERE name = $1`, name).
		Scan(&setting, &unit)
	return
}

// pgIsLocal 判断 PG 是否与本进程在同一台机器（localhost / 回环 / unix socket）。
func (d *DB) pgIsLocal() bool {
	h := strings.ToLower(d.pgHost())
	switch h {
	case "", "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}
	return strings.HasPrefix(h, "/") // unix socket 路径
}

// pgHost 从 DSN 里取 host。取不到就返回空串（按同机对待 —— 保守）。
func (d *DB) pgHost() string {
	if d.dsn == "" {
		return ""
	}
	u, err := url.Parse(d.dsn)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// parsePgValue 把 (setting, unit) 归一化成「字节数」或「纯数值」。
func parsePgValue(setting, unit string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(setting), 64)
	if err != nil {
		return 0, false
	}
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "8kb":
		return n * 8192, true
	case "kb":
		return n * 1024, true
	case "mb":
		return n * 1024 * 1024, true
	case "gb":
		return n * 1024 * 1024 * 1024, true
	case "tb":
		return n * 1024 * 1024 * 1024 * 1024, true
	case "b", "":
		return n, true
	default:
		// ms / s / min 等非容量单位：值本身可比较，按裸数值返回。
		return n, true
	}
}

// parsePgSize 把带单位的人类写法解析成字节（"16MB" / "512m" / "1GB"）。
// 纯数字按字节处理 —— 只有配置文件会写纯数字，那时 PG 也按字节理解。
func parsePgSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, false
	}
	num, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, false
	}
	mult := float64(1)
	switch strings.ToLower(strings.TrimSpace(s[i:])) {
	case "", "b":
		mult = 1
	case "k", "kb":
		mult = 1024
	case "m", "mb":
		mult = 1024 * 1024
	case "g", "gb":
		mult = 1024 * 1024 * 1024
	case "t", "tb":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	return int64(num * mult), true
}

// unitSuffix 只是为了让日志里的旧值带上单位，比如 "16384kB"。
func unitSuffix(unit string) string {
	u := strings.TrimSpace(unit)
	if u == "" {
		return ""
	}
	return u
}

// pgSameSetting 判断当前值是否已经等于目标值。
//
// 分两条路：
//   - 两边都能解成数字 → 按字节/数值比（"16384"+kB 与 "16MB" 相等）
//   - 解不了（枚举值：wal_compression 的 pglz/lz4/zstd、on/off、修正符号等）
//     → 归一化成布尔/小写字符串再比。
//
// 枚举那条不能省：wal_compression 在 PG16 里 "pglz" 与 "on" 是同一个意思，
// 按字符串比会被当成不同值，于是每次启动都白写一遍（实跑日志里就是这么冒出来的）。
func pgSameSetting(cur, unit, want string) bool {
	c := strings.TrimSpace(cur)
	w := strings.TrimSpace(want)
	if cb, ok := parsePgValue(c, unit); ok {
		// 先试纯数值，再试带单位容量。
		// 顺序不能反：random_page_cost 的 1.1 如果先过 parsePgSize，
		// 会被截成 int64(1)（无单位按字节），于是 1.1 != 1 被当成不同值，
		// 每次启动都白写一遍 —— 实跑日志里的 "1.1 -> 1.1" 就是这么来的。
		if wf, err := strconv.ParseFloat(w, 64); err == nil {
			return cb == wf
		}
		if wb, ok := parsePgSize(w); ok {
			return cb == float64(wb)
		}
	}
	// 枚举/布尔：先把各种「开」的写法统一，再退回小写比较。
	if pgEnabled(c) && pgEnabled(w) {
		return true
	}
	return strings.EqualFold(c, w)
}

// pgEnabled：PG 里表示「开」的各种写法。
// wal_compression 的压缩算法名（pglz/lz4/zstd）也是「开」。
func pgEnabled(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "true", "yes", "1", "pglz", "lz4", "zstd":
		return true
	}
	return false
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTP"[exp])
}

// quotePgLiteral 生成 PG 字符串字面量。值全部来自本文件常量表，
// 但仍然按字面量转义，避免以后有人从配置里读值进来时留下注入面。
func quotePgLiteral(v string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `'`, `''`) + "'"
}

// EnsurePgTuning 是上面两步的统一入口：先自检共享内存，再落调优参数。
// 在启动时同步调用一次即可 —— 这两步都是一两条查询的量级，不拖启动。
func (d *DB) EnsurePgTuning(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d.CheckSharedMemory(tctx)
	d.ApplyRuntimeTuning(tctx)
}
