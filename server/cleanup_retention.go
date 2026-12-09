package server

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 任务流量与 LLM 记录的保留期清理。
//
// 背景：每个任务一个独立抓包库（data/traffic-tasks/<taskID>），默认永久保留。
// 跑大站时单个任务能到 5-7 GB —— 上游那台 4 GB / 50 GB 的机器上堆到 24 GB
// 把磁盘吃满，PostgreSQL 写不进去，全站登录报「数据源暂时不可用」。
//
// 安全边界（三条都不能松）：
//  1. 只清终态任务（done / failed / timeout）。running / created / paused
//     绝不动 —— 那可能是正在抓的证据。
//
//     注意 tasks.status 的取值只有 created/running/paused/done/failed/timeout
//     （见 schema 的 tasks_status_check），并没有 stopped/exhausted —— 那是
//     意图节点的状态，不是任务的。上游在这里写了两个不存在的值，等于漏掉了
//     failed 与 timeout，而这两个恰恰是最容易留下垃圾流量的终态。
//  2. 只删 data/traffic-tasks/<id> 这一个目录。任务本身、资产、漏洞、
//     对话记录一概不碰。
//  3. 保留天数 = 0（默认）时整个功能关闭，不自作主张替部署者删证据。
//
// 已绑定到 finding 的证据不在这个目录里（在 evidence store），所以清流量
// 不会让已完成任务报的漏洞失去凭证 —— 这一点和 deleteAllTraffic 的口径一致。
//
// 未移植：上游的 startRefreshTokenJanitor（清理 auth.refresh.* 设置行）。
// 那个机制依赖「refresh 票落库 + 90 秒宽限窗口」的旋转流程；本仓库的续签是
// 无状态的（用旧 token 换新 token，只在响应头下发，不写库），settings 里
// 根本不会有 auth.refresh.* 行，搬过来是永远扫不到东西的死代码。

const (
	settingTrafficRetentionDays = "traffic.retention_days"

	// 默认 0 = 不自动清。要启用得显式设天数。
	defaultTrafficRetentionDays = 0

	// 每 6 小时看一次。这个频率对「几天前的东西该清了」足够了，也不至于
	// 每次扫目录给磁盘添负担。
	trafficRetentionInterval = 6 * time.Hour
)

// retentionTick 是后台循环的实际间隔，可用 ARTEX_RETENTION_TICK 覆盖（如 "20s"）。
//
// 为什么留这个口子：这条循环原本永远等 6 小时才走第二遍，等于从未被验证过 ——
// 出问题只会表现为「保留期配了但东西一直不清」，而且要等半年才看得出来。
// 覆盖值下限 5 秒，避免误配成 0 变成忙等。启动时把生效间隔打进日志。
func retentionTick() time.Duration {
	v := strings.TrimSpace(os.Getenv("ARTEX_RETENTION_TICK"))
	if v == "" {
		return trafficRetentionInterval
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 5*time.Second {
		log.Printf("[retention] ARTEX_RETENTION_TICK=%q 无效或过小，回落 %s", v, trafficRetentionInterval)
		return trafficRetentionInterval
	}
	log.Printf("[retention] tick 间隔被 ARTEX_RETENTION_TICK 覆盖为 %s", d)
	return d
}

// trafficRetentionDays 读保留天数。读不到 / 非法 / 负数一律回落默认（关闭）。
func (m *Manager) trafficRetentionDays() int {
	if m == nil || m.pg == nil {
		return defaultTrafficRetentionDays
	}
	v, ok, err := m.pg.GetSetting(settingTrafficRetentionDays)
	if err != nil || !ok {
		return defaultTrafficRetentionDays
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultTrafficRetentionDays
	}
	return n
}

// SetTrafficRetentionDays 写保留天数（UI 用）。0 = 关闭自动清理。
func (m *Manager) SetTrafficRetentionDays(days int) error {
	if days < 0 {
		days = 0
	}
	return m.pg.SetSetting(settingTrafficRetentionDays, strconv.Itoa(days))
}

// startTrafficRetention 启动即清一次（历史遗留可能早就过期），之后每 6 小时。
// 和 startLLMRecordsRetention 同一个模式：保留期为 0 时 clean() 直接返回。
func (m *Manager) startTrafficRetention() {
	clean := func() {
		days := m.trafficRetentionDays()
		if days <= 0 {
			return
		}
		n, freed, err := m.purgeExpiredTaskTraffic(days)
		if err != nil {
			log.Printf("[traffic-retention] 清理失败: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[traffic-retention] 已清理 %d 个结束超过 %d 天的任务流量，释放 %.1f MB",
				n, days, float64(freed)/1048576)
		}
	}
	clean()
	go func() {
		t := time.NewTicker(retentionTick())
		defer t.Stop()
		for range t.C {
			clean()
		}
	}()
}

// purgeExpiredTaskTraffic 删掉「已结束且最后更新早于 N 天前」的任务流量目录。
//
// 返回 (删了几个目录, 释放字节数, error)。数据库查询失败时返回 error 且
// 一个都不删 —— 不能把「查不到」当成「都过期了」。
func (m *Manager) purgeExpiredTaskTraffic(days int) (int, int64, error) {
	if days <= 0 {
		return 0, 0, nil
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)

	rows, err := m.pg.Query(`
		SELECT id, coalesce(name,'')
		FROM tasks
		WHERE deleted_at IS NULL
		  AND status IN ('done','failed','timeout')
		  AND updated_at < $1`, cutoff)
	if err != nil {
		return 0, 0, err
	}
	type cand struct {
		id   int64
		name string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.name); err != nil {
			continue
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	var (
		n     int
		freed int64
	)
	for _, c := range cands {
		p := filepath.Join(m.dir, "traffic-tasks", strconv.FormatInt(c.id, 10))
		info, statErr := os.Stat(p)
		if statErr != nil || !info.IsDir() {
			continue
		}
		sz := pathSize(p)
		if err := os.RemoveAll(p); err != nil {
			log.Printf("[traffic-retention] 删 %s 失败: %v", p, err)
			continue
		}
		n++
		freed += sz
		log.Printf("[traffic-retention] 删除任务 #%d(%s) 的流量 %.1f MB", c.id, c.name, float64(sz)/1048576)
	}
	return n, freed, nil
}
