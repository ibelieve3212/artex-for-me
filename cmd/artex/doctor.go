// doctor.go —— `artex doctor` 部署预检子命令。
//
// 只读检查：不启动服务、不写 DB；data 目录可写性用临时文件探测（随测随删）。
// 每项打印 OK/WARN/FAIL/SKIP + 一行说明，结尾汇总；有 FAIL 退出码 1。
//
// 存在的意义：`docker compose up` 之后服务起来了但 LLM 没配、PG 连错库、
// 前端没内嵌、共享内存太小 —— 这些全躺在日志里，得一条条翻。一条命令说完。
package main

import (
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
)

// doctorStatus 是单项预检结论。SKIP 用于前置条件不满足（如 DB 不可达时查不了
// LLM profile）。
type doctorStatus int

const (
	docOK doctorStatus = iota
	docWarn
	docFail
	docSkip
)

func (s doctorStatus) String() string {
	switch s {
	case docOK:
		return "OK  "
	case docWarn:
		return "WARN"
	case docFail:
		return "FAIL"
	case docSkip:
		return "SKIP"
	}
	return "?"
}

type doctorItem struct {
	status doctorStatus
	name   string
	note   string
}

// runDoctor 跑全部预检并打印报告；返回进程退出码（有 FAIL → 1）。
func runDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8787", "HTTP listen address")
	dataDir := fs.String("data", filepath.Join(config.BaseDir(), "data"), "data directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	fmt.Printf("ARTEX doctor —— 部署预检（只读，不启动服务、不写 DB）\n\n")
	var items []doctorItem
	check := func(status doctorStatus, name, note string) {
		items = append(items, doctorItem{status, name, note})
		fmt.Printf("[%s] %s: %s\n", status, name, note)
	}

	// 1. PostgreSQL 可连接。轻量 ping，不走 Open 的迁移/seed。
	dsn, source, dsnErr := db.DSN()
	dbOK := false
	var pg *db.DB
	if dsnErr != nil {
		check(docFail, "PostgreSQL", dsnErr.Error())
	} else if p, err := db.Open(dsn); err != nil {
		check(docFail, "PostgreSQL", fmt.Sprintf("连接失败（来源: %s): %v", source, err))
	} else {
		pg = p
		dbOK = true
		defer pg.Close()
		check(docOK, "PostgreSQL", fmt.Sprintf("可连接（来源: %s; %s)", source, config.Redact(dsn)))
	}

	// 2. LLM profile 已配置（DB 不可达则 SKIP）
	if !dbOK {
		check(docSkip, "LLM profile", "DB 不可达，跳过（请先在 UI 配置）")
	} else if n, err := countLLMProfiles(pg); err != nil {
		check(docWarn, "LLM profile", "读 llm_profiles 失败: "+err.Error())
	} else if n == 0 {
		check(docWarn, "LLM profile", "未配置任何 LLM profile，探索无法运行；请在 UI「LLM」页添加")
	} else {
		check(docOK, "LLM profile", fmt.Sprintf("已配置 %d 个", n))
	}

	// 3. data 目录可写（临时文件探测，随测随删）
	if st, err := os.Stat(*dataDir); err != nil {
		check(docWarn, "data 目录", fmt.Sprintf("%s 不存在（启动时会自动创建）", *dataDir))
	} else if !st.IsDir() {
		check(docFail, "data 目录", fmt.Sprintf("%s 不是目录", *dataDir))
	} else if f, err := os.CreateTemp(*dataDir, ".doctor-*"); err != nil {
		check(docFail, "data 目录", fmt.Sprintf("%s 不可写: %v", *dataDir, err))
	} else {
		_ = f.Close()
		_ = os.Remove(f.Name())
		check(docOK, "data 目录", *dataDir+" 可写")
	}

	// 4. 前端是否内嵌进二进制。未内嵌 = 发布版构建忘了 -tags embedui，
	//    访问首页会拿到「前端未内嵌到此二进制」的提示。
	if embedsWebUI {
		check(docOK, "前端内嵌", "二进制含内嵌前端（-tags embedui）")
	} else {
		check(docWarn, "前端内嵌", "未内嵌前端：开发态用 next dev；发布请用 -tags embedui 构建")
	}

	// 5. 共享内存 vs shared_buffers。这段报错文字指向磁盘（"No space left on device"），
	//    实际缺的是 /dev/shm，把人带偏过很多次。
	if dbOK {
		checkSharedMemory(pg, dsn, check)
	} else {
		check(docSkip, "共享内存", "DB 不可达，跳过")
	}

	// 6. LLM 调用墙钟：环境变量非法时不报错，而是静默回落默认值，
	//    所以这里显式回显一次，让运维看见实际生效的值。
	if v := strings.TrimSpace(os.Getenv("ARTEX_LLM_CALL_TIMEOUT")); v == "" {
		check(docOK, "LLM 墙钟", "未设置，使用默认 600s")
	} else if _, err := time.ParseDuration(v + "s"); err != nil {
		check(docWarn, "LLM 墙钟", fmt.Sprintf("ARTEX_LLM_CALL_TIMEOUT=%q 非法（应为非负整数秒），运行时按 600s 处理", v))
	} else {
		check(docOK, "LLM 墙钟", "ARTEX_LLM_CALL_TIMEOUT = "+v+"s")
	}

	// 7. 监听地址暴露面：非 loopback = 全网卡可达，确认有前置认证/防护。
	if doctorLoopback(*addr) {
		check(docOK, "监听暴露面", fmt.Sprintf("监听 %s 为 loopback，仅本机可达", *addr))
	} else {
		check(docWarn, "监听暴露面", fmt.Sprintf("监听 %s 非 loopback，界面/API 对本网可达；确认已设强密码或有前置防护", *addr))
	}

	// 8. skills 目录（worker 的能力来源，缺了会静默降级）
	skillDir := os.Getenv("ARTEX_SKILL_DIR")
	if skillDir == "" {
		skillDir = filepath.Join(config.BaseDir(), "skills")
	}
	if st, err := os.Stat(skillDir); err != nil || !st.IsDir() {
		check(docWarn, "skills 目录", fmt.Sprintf("%s 不存在——worker 将没有可用技能", skillDir))
	} else if n := countDirs(skillDir); n == 0 {
		check(docWarn, "skills 目录", skillDir+" 为空")
	} else {
		check(docOK, "skills 目录", fmt.Sprintf("%s（%d 个技能）", skillDir, n))
	}

	// 汇总：有 FAIL 退出码 1
	var nOK, nWarn, nFail, nSkip int
	for _, it := range items {
		switch it.status {
		case docOK:
			nOK++
		case docWarn:
			nWarn++
		case docFail:
			nFail++
		case docSkip:
			nSkip++
		}
	}
	fmt.Printf("\n汇总：OK %d · WARN %d · FAIL %d · SKIP %d\n", nOK, nWarn, nFail, nSkip)
	if nFail > 0 {
		fmt.Println("存在 FAIL 项，请先修复再启动。")
		return 1
	}
	return 0
}

func countLLMProfiles(pg *db.DB) (int, error) {
	var n int
	err := pg.QueryRow(`SELECT count(*) FROM llm_profiles`).Scan(&n)
	return n, err
}

// countDirs 数目录下的子目录数（技能按子目录组织）。
func countDirs(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() {
			n++
		}
	}
	return n
}

// checkSharedMemory 把 shared_buffers 与 /dev/shm 放在一起看。
// 判据是 2×shared_buffers：并行查询/VACUUM 的共享内存段按 shared_buffers 比例
// 申请，留一倍余量才不会等并发上来才炸。
func checkSharedMemory(pg *db.DB, dsn string, check func(doctorStatus, string, string)) {
	var sbRaw, unit string
	if err := pg.QueryRow(`SELECT setting, COALESCE(unit,'') FROM pg_settings WHERE name='shared_buffers'`).Scan(&sbRaw, &unit); err != nil {
		check(docSkip, "共享内存", "读 shared_buffers 失败: "+err.Error())
		return
	}
	var dst string
	_ = pg.QueryRow(`SELECT setting FROM pg_settings WHERE name='dynamic_shared_memory_type'`).Scan(&dst)
	total, shmOK := shmBytes("/dev/shm")
	st, note := shmVerdict(sbRaw, unit, dst, dsn, int64(total), shmOK)
	check(st, "共享内存", note)
}

// shmVerdict 是共享内存检查的全部判断，纯函数：不连库、不读盘。
//
// 抽出来的理由是可测性。这条检查原本只能连上一个真的 PG 才能跑到，于是
// 「PG 在别的容器时别乱报」这个分支在开发机上永远执行不到 —— 正是它被漏掉、
// 让镜像里的 doctor 对着一篇无关的 /dev/shm 报 WARN 的原因。纯函数能把
// 同机/异机、够/不够 四种组合都在本地钉死。
//
// 参数：shared_buffers 的裸值与单位（pg_settings.setting/unit）、
// dynamic_shared_memory_type、DSN、本进程看到的 /dev/shm 大小与其可读性。
func shmVerdict(sbRaw, unit, dst, dsn string, shmTotal int64, shmOK bool) (doctorStatus, string) {
	if dst != "" && dst != "posix" {
		return docOK, fmt.Sprintf("dynamic_shared_memory_type=%s，不使用 /dev/shm", dst)
	}
	if !shmOK {
		return docSkip, "/dev/shm 不可读（非 Linux）"
	}
	sb := int64(parsePGBytes(sbRaw, unit))
	need := sb * 2

	// 关键在于「本进程的 /dev/shm 是否代表 PG 的」。
	// PG 跑在别的容器/主机时（compose 里常见：app 与 pg 两个服务），本进程看到的是
	// 自己容器的 64MB，和 PG 无关 —— 这时报 WARN 只会制造噪音，还会让人去改错地方。
	// 与 db.CheckSharedMemory 同一口径：只有同机才断言。
	if host, local := dsnHost(dsn); !local {
		return docOK, fmt.Sprintf(
			"shared_buffers=%s → PG 侧 /dev/shm 需 ≥ %s。PG 不在本机（host=%s），本进程的 /dev/shm=%s 与它无关；检查：docker exec <pg容器> df -h /dev/shm（compose 部署请在 postgres 服务加 shm_size: 512m）",
			humanBytes(sb), humanBytes(need), host, humanBytes(shmTotal))
	}

	if shmTotal < need {
		return docWarn, fmt.Sprintf(
			"/dev/shm=%s < shared_buffers(%s) 的两倍 %s —— 并行 VACUUM/查询会报 「could not resize shared memory segment ... No space left on device」（缺的是共享内存，不是磁盘）。容器部署修法：compose 的 postgres 服务加 shm_size: 512m，或本机部署时放大 /dev/shm",
			humanBytes(shmTotal), humanBytes(sb), humanBytes(need))
	}
	return docOK, fmt.Sprintf("/dev/shm=%s ≥ 需求 %s（shared_buffers=%s）",
		humanBytes(shmTotal), humanBytes(need), humanBytes(sb))
}

// doctorLoopback 判定监听地址是否只绑回环。空 host(:8787) = 全网卡，不算回环。
func doctorLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// dsnHost 从 DSN 里取 host，并判断 PG 是否与本进程同机。
//
// 同机 = localhost / 回环 / unix socket / 空 host。空 host 按同机处理是保守选择：
// 那时 PG 一定在本地（默认 unix socket），断言不会误伤。
func dsnHost(dsn string) (string, bool) {
	if strings.TrimSpace(dsn) == "" {
		return "", true
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", true
	}
	h := strings.ToLower(u.Hostname())
	switch h {
	case "", "localhost", "127.0.0.1", "::1":
		return h, true
	}
	if strings.HasPrefix(h, "/") { // unix socket 路径
		return h, true
	}
	return h, false
}
