// Package db is the PostgreSQL data source for ARTEX (取代旧 graph 单文件 SQLite)。
// 它打开连接、应用 schema、并 seed 内置 agent 与变量目录。
package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver ("pgx")
)

//go:embed schema.sql
var schemaSQL string

const schemaMigrationLockKey int64 = 7337741001

// maxOpenConns 是默认连接池上限。高并发（例如 1000 workers）场景下可通过
// ARTEX_DB_MAX_CONNS 按 PostgreSQL 的 max_connections 上调（如 80~200）；默认值
// 48 远低于 PG 默认 max_connections=100，留足余量给运维/并发实例。
const maxOpenConns = 48

func configuredMaxOpenConns() int {
	if raw := strings.TrimSpace(os.Getenv("ARTEX_DB_MAX_CONNS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 8 && n <= 500 {
			return n
		}
	}
	return maxOpenConns
}

var schemaDeadlockRetryDelays = [...]time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
}

type schemaExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func isPostgresDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func applySchemaWithRetry(ctx context.Context, execer schemaExecer, sleep func(time.Duration)) error {
	for attempt := 0; ; attempt++ {
		if _, err := execer.ExecContext(ctx, schemaSQL); err != nil {
			if !isPostgresDeadlock(err) || attempt >= len(schemaDeadlockRetryDelays) {
				return err
			}
			sleep(schemaDeadlockRetryDelays[attempt])
			continue
		}
		return nil
	}
}

// withSchemaMigrationLock pins the session-level lock to one checked-out
// connection. Running pg_advisory_lock through *sql.DB is incorrect because a
// later schema or unlock call may use a different pooled PostgreSQL session.
func withSchemaMigrationLock(ctx context.Context, sqlDB *sql.DB, action func(*sql.Conn) error) (err error) {
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, schemaMigrationLockKey); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	defer func() {
		if _, unlockErr := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, schemaMigrationLockKey); unlockErr != nil && err == nil {
			err = fmt.Errorf("advisory unlock: %w", unlockErr)
		}
	}()
	return action(conn)
}

// coordinateWithSchemaMigration makes long, multi-table archive transactions
// mutually exclusive with startup DDL while allowing ordinary runtime queries
// to continue normally.
func coordinateWithSchemaMigration(tx *sql.Tx) error {
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, schemaMigrationLockKey); err != nil {
		return fmt.Errorf("coordinate with schema migration: %w", err)
	}
	return nil
}

// DSN resolves the PostgreSQL connection string and reports where it came from.
// Precedence: env ARTEX_PG_DSN > config file (config.json). There is no
// built-in default — it errors if neither source is configured.
func DSN() (dsn, source string, err error) {
	return config.PostgresDSN()
}

// DB wraps the shared *sql.DB. PG handles its own connection pool + concurrency
// (MVCC), so unlike the old SQLite store there is no process-wide write mutex.
type DB struct {
	*sql.DB
	// dsn 仅供诊断用（如判断 PG 是否与本进程同机）。不含密码，用 config.Redact 取用时再说。
	dsn string
	// meta 缓存只读配置表（settings / agents / current_prompt / tools / visibility / mcp），
	// 写路径同步失效，避免高并发 worker 启动时把连接池打满。
	meta *metaCache
	// work 是同一份数据库的**另一个连接池**，专供引擎/派发器/agent 工具使用。
	//
	// 为什么要拆：database/sql 的连接获取队列是先进先出、没有优先级。几百个 worker
	// 同时要连接时，API 的请求和 worker 的请求排在同一条队里，API 只是「排得少的
	// 那个」——它不插队，于是界面看起来像挂了，而 DB 本身毫无压力。
	//
	// 拆成两个池就给了 API 一条永远属于自己的 12 条，worker 打满只影响任务快慢。
	// 注意总量不变（12+36=48）：这不是「更多连接」，是「谁能用哪几条」。
	work *DB
}

// ensureDatabase connects to the postgres system database and creates the target
// database if it does not exist. dsn must be a postgres:// URL.
func ensureDatabase(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil // unparseable DSN — let the normal Open fail with a clear error
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName == "" || dbName == "postgres" {
		return nil
	}
	// connect to the postgres maintenance database instead
	adminDSN := *u
	adminDSN.Path = "/postgres"
	admin, err := sql.Open("pgx", adminDSN.String())
	if err != nil {
		return nil // best-effort; let Open surface the real error
	}
	defer admin.Close()
	if err := admin.Ping(); err != nil {
		return nil
	}
	var exists bool
	_ = admin.QueryRow(`SELECT true FROM pg_database WHERE datname=$1`, dbName).Scan(&exists)
	if !exists {
		if _, err := admin.Exec(`CREATE DATABASE "` + dbName + `"`); err != nil {
			return fmt.Errorf("create database %q: %w", dbName, err)
		}
	}
	return nil
}

// Open connects, applies the schema (idempotent), and seeds builtin rows.
func Open(dsn string) (*DB, error) {
	if err := ensureDatabase(dsn); err != nil {
		return nil, err
	}
	budget := config.DBBudgetPolicy()
	sqlDB, err := openPool(dsn, budget.API)
	if err != nil {
		return nil, err
	}
	// database/sql 默认不限制连接数：池里没有空闲连接时会无条件新建，一路顶到
	// PostgreSQL 的 max_connections（默认 100）才被拒，于是高峰期的查询拿到的是
	// `FATAL: sorry, too many clients already` 这种**错误**。封顶之后超额查询改为
	// 排队等待空闲连接——同样的负载下变成变慢而不是报错，调用方不必再去区分
	// "读不到"和"没有"。maxOpenConns 要留出余量给 psql / reset-password.sh 以及
	// 可能并存的其他实例；若 max_connections 调低过，这里也要跟着往下调。
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping postgres (%s): %w", config.Redact(dsn), err)
	}
	d := &DB{DB: sqlDB, dsn: dsn, meta: newMetaCache()}
	if budget.Split() {
		workPool, err := openPool(dsn, budget.Worker)
		if err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("open worker pool: %w", err)
		}
		// 两个句柄共享同一个 meta 缓存：配置表只有一份，缓存分两份会互相看不见失效。
		d.work = &DB{DB: workPool, dsn: dsn, meta: d.meta}
		log.Printf("[db] 连接预算：API=%d worker=%d 合计=%d（工作池与主池同库不同池，总量不变）",
			budget.API, budget.Worker, budget.Total())
	} else {
		log.Printf("[db] 连接预算：单池 %d 条（worker 池已关闭）", budget.API)
	}
	// pgx runs multi-statement Exec via the simple protocol when there are no args.
	// Keep the dedicated lock connection checked out until both DDL and seeding
	// finish so concurrent application instances cannot initialize out of order.
	err = withSchemaMigrationLock(context.Background(), sqlDB, func(conn *sql.Conn) error {
		if err := applySchemaWithRetry(context.Background(), conn, time.Sleep); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
		if err := d.seedBuiltins(); err != nil {
			return fmt.Errorf("seed builtins: %w", err)
		}
		return nil
	})
	if err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := d.checkConnBudget(budget); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// builtinAgent describes one of the fixed agents and its prompt-variable catalog.
type builtinAgent struct {
	key, name, role, desc string
	vars                  []promptVar
	interactiveShell      bool // 建行时的默认交互式 shell 开关；ON CONFLICT 不覆盖用户后续手动开关
	runSeconds            *int // 建行时的单次 run 墙钟上限(秒)；nil=用种子默认(1200)，0=不限时
}

type promptVar struct{ name, desc, example, source string }

// intp 返回 v 的指针，用于给 builtinAgent 可选字段(如 runSeconds)显式取值。
func intp(v int) *int { return &v }

// builtinAgents mirrors docs §5(a). 内置工具不入库；这里只 seed agent + 变量目录。
// 注：planner/worker/mainagent/auto 的交互式 shell 默认由下方 interactive_shell_default_v1
// 块统一置 true（尊重后续 toggle）；这里的 interactiveShell 只给需要「建行即默认开」的新 agent。
var builtinAgents = []builtinAgent{
	{"goals", "目标拆解", "goals", "把渗透任务目标拆解成若干独立、可验证的子目标。", []promptVar{
		{"EngagementDescription", "任务描述（测试对象/背景）", "测试 example.com 站点", "exploration"},
		// Now 是全局 runtime 变量(见 server.globalPromptVars),不再在各 agent 目录里
		// 重复定义,否则 withGlobalVars 追加时会与全局项撞名。
	}, false, nil},
	{"planner", "规划", "planner", "读取态势、判定目标，只在确有未覆盖的新方向时补充探索意图（每任务一个规划循环）。", []promptVar{
		{"Goal", "任务总目标", "拿下 example.com 的管理员权限", "exploration"},
		{"AssetSummary", "资产计数/类型分布摘要(可选)", "domain:3 ip:5 site:2", "distilled"},
	}, false, nil},
	{"mainagent", "主", "main", "人机接口：观察进展，把人的意图落成 hint 或高优先级意图。", []promptVar{
		{"Goal", "当前任务目标", "拿下 example.com 的管理员权限", "exploration"},
		{"AssetSummary", "开局态势摘要(可选)", "domain:3 ip:5", "distilled"},
		{"FindingsSummary", "已确认漏洞摘要(可选)", "high:1 medium:2", "distilled"},
	}, false, nil},
	{"worker", "执行", "worker", "领取一条意图执行，把发现的事实/漏洞写回知识图谱后停止。", []promptVar{
		{"ProxyAddr", "记录代理地址(驱动 if 双文案)", "127.0.0.1:8080", "runtime"},
		{"WorkerName", "worker 自我标识(可选)", "worker-1", "runtime"},
	}, false, nil},
	// Auto:内置「平台操作」agent。不参与渗透编排循环,经对话页驱动,用工具操作平台。
	{"auto", "Auto", "assistant", "平台操作助手：用工具管理任务(建/看/暂停/给提示)与资产，并可创建/修改 skill、自定义工具、MCP。", nil, false, nil},
	// 渗透测试:内置「独立渗透」agent。经对话页驱动,一人从侦察到收尾走完整条渗透链,自己规划自己执行自己验证。默认开启交互式 shell。
	{"pentest", "渗透测试", "assistant", "独立渗透 agent：一人从侦察→找攻击面→深入利用→验证→收尾走完整条链，自己规划、自己执行、自己对抗式验证。", nil, true, intp(0)},
	// worker.intranet 是 worker 的内网期提示词变体，不是能单独跑的 agent：
	// 运行时工具解析固定用 key "worker"（见 agent/worker.go 的 workerSystem），
	// 所以不要给它挂工具/技能绑定（挂了也永远不会生效，只会让清单失真）。
	// 它存在的唯一意义是：让「内网纪律」那段正文可以被单独编辑，而不用污染
	// 没有立足点的任务的正文。
	{"worker.intranet", "执行（内网期）", "worker", "worker 的内网期提示词变体：正文多一段内网纪律，任务已有存活立足点时启用。", nil, false, nil},
}

// seedBuiltins inserts the fixed built-in agents and their variable catalog (idempotent).
func (d *DB) seedBuiltins() error {
	for _, a := range builtinAgents {
		var agentID int64
		err := d.QueryRow(`
INSERT INTO agents(key, name, description, role, builtin, enabled, interactive_shell, run_seconds)
VALUES ($1, $2, NULLIF($3,''), $4, true, true, $5, COALESCE($6, 1200))
ON CONFLICT (key) DO UPDATE SET name = EXCLUDED.name, description = EXCLUDED.description
RETURNING id`, a.key, a.name, a.desc, a.role, a.interactiveShell, a.runSeconds).Scan(&agentID)
		if err != nil {
			return fmt.Errorf("agent %s: %w", a.key, err)
		}
		for _, v := range a.vars {
			if _, err := d.Exec(`
INSERT INTO agent_prompt_vars(agent_id, var_name, description, example, source)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (agent_id, var_name) DO UPDATE
  SET description = EXCLUDED.description, example = EXCLUDED.example, source = EXCLUDED.source`,
				agentID, v.name, v.desc, v.example, v.source); err != nil {
				return fmt.Errorf("agent %s var %s: %w", a.key, v.name, err)
			}
		}
	}
	// Drop catalog entries for variables that were renamed, so the white-list no
	// longer advertises a name templates can't resolve (EngagementTitle→Description).
	// 'Now' 从各 agent 目录提升为全局 runtime 变量后,旧库里 goals 仍残留一条 'Now'
	// 会与全局项撞名(前端变量列表 key 重复);一并清掉。
	if _, err := d.Exec(`DELETE FROM agent_prompt_vars WHERE var_name IN ('EngagementTitle', 'CoverageGaps', 'Now')`); err != nil {
		return fmt.Errorf("cleanup renamed vars: %w", err)
	}
	// Default-on interactive_shell for the runtime agents (planner/worker/mainagent/auto)
	// ONCE — respects a later user toggle-off (guarded by a settings flag). goals(one-shot
	// decomposer) stays off. Runs after the column exists (schema applied before seed).
	if v, _, _ := d.GetSetting("interactive_shell_default_v1"); v != "true" {
		if _, err := d.Exec(`UPDATE agents SET interactive_shell=true WHERE key IN ('planner','worker','mainagent','auto')`); err != nil {
			return fmt.Errorf("seed interactive_shell defaults: %w", err)
		}
		_ = d.SetSetting("interactive_shell_default_v1", "true")
	}
	// Seed the built-in browser (Playwright) MCP once — DISABLED by default (用户
	// 需要时自行启用), no proxy by default. The traffic-capture toggle injects/strips
	// the recording proxy + CA at runtime (server.Manager.syncBrowserMCPProxy).
	// Insert only if absent so we never clobber user edits (args/env/enabled/
	// visibility) on restart.
	if _, err := d.Exec(`
INSERT INTO mcp_servers(name, transport, command, args, env, enabled)
VALUES ('browser', 'stdio', 'npx', $1, '{}', false)
ON CONFLICT (name) DO NOTHING`,
		`["@playwright/mcp","--headless"]`); err != nil {
		return fmt.Errorf("seed browser mcp: %w", err)
	}
	// NOTE: the placeholder ScopeSentry data-source MCP (empty URL + empty X-API-Key,
	// disabled) is seeded directly in schema.sql §F so a raw `psql < schema.sql` init
	// also gets it. schema.sql is Exec'd on every startup, so it stays idempotent.
	if err := d.SeedBuiltinSkillVisibility(); err != nil {
		return fmt.Errorf("seed skill visibility: %w", err)
	}
	if err := d.seedDefaultInterceptRules(); err != nil {
		return fmt.Errorf("seed intercept rules: %w", err)
	}
	if err := d.seedDefaultInterceptRulesV2(); err != nil {
		return fmt.Errorf("seed intercept rules v2: %w", err)
	}
	if err := d.seedDefaultInterceptRulesV3(); err != nil {
		return fmt.Errorf("seed intercept rules v3: %w", err)
	}
	if err := d.seedDefaultInterceptRulesV4(); err != nil {
		return fmt.Errorf("seed intercept rules v4: %w", err)
	}
	if err := d.seedDefaultAssetInterceptRules(); err != nil {
		return fmt.Errorf("seed asset intercept rules: %w", err)
	}
	return nil
}

// seedDefaultAssetInterceptRules inserts the built-in asset blocklist (fuzzy
// domain matches for government / education sites) once on first startup. Gated
// by a settings flag so a user's later disable/delete is never resurrected on
// restart — same policy as the intercept-rule seed.
func (d *DB) seedDefaultAssetInterceptRules() error {
	if v, _, _ := d.GetSetting("asset_intercept_default_rules_v1"); v == "done" {
		return nil
	}
	rules := []struct {
		kind    string
		pattern string
		note    string
	}{
		{"fuzzy_domain", ".gov", "[内置] 政府网站 (.gov)"},
		{"fuzzy_domain", ".gov.cn", "[内置] 政府网站 (.gov.cn)"},
		{"fuzzy_domain", ".edu", "[内置] 教育网站 (.edu)"},
		{"fuzzy_domain", ".edu.cn", "[内置] 教育网站 (.edu.cn)"},
	}
	for _, r := range rules {
		if _, err := d.Exec(`
INSERT INTO asset_intercept_rules(enabled, kind, pattern, note, builtin)
VALUES (true, $1, $2, $3, true)
ON CONFLICT DO NOTHING`, r.kind, r.pattern, r.note); err != nil {
			return fmt.Errorf("asset rule %q: %w", r.pattern, err)
		}
	}
	return d.SetSetting("asset_intercept_default_rules_v1", "done")
}

// builtinSkillVisibility maps a shipped skill's directory name → the built-in
// agent keys that should see it by default. The skill FILES themselves live on the
// filesystem (SkillDir, loaded by norma at runtime); DB only carries this visibility
// binding.
//
// 口径：以改版 ARTEX-private 的分配表为基底，按各 SKILL.md 正文职责与本仓实际
// 存在的 agent 布局（worker / pentest / planner / mainagent / auto / verifier /
// retester / reporter / kb_curator）逐一核对分配：
//   - recon / vuln-scan / exploit / internal / chains-* / 专项：绑给 worker + pentest
//     （本仓没有独立 exploit/cloud/avevasion/payout_analyst 四个角色，原本只给它们的
//     memshell-fallback / c2-supershell / cloud-security / payout-flow-analysis 归并给
//     worker + pentest，免得落在磁盘上完全孤立）；
//   - chains-recon / chains-meta / redteam-setup 同时给 planner（规划期侦察收手与转向）；
//   - playwright-cli（容器已常驻共享浏览器 broker）给 worker + pentest + verifier + retester；
//   - chains-web / chains-priv / api-recon 同时给 verifier / retester（验证与复测期常用）；
//   - kb-finding-merge 给 mainagent + pentest + reporter（收尾去重与报告汇总）；
//   - 自包含且自带完整参考册的 kbc-*（kbc-cdn-origin-tracing / kbc-pentest-execution /
//     kbc-pentest-redteam）给 worker + pentest；
//   - 不默认开启（仍保留在技能库可手动按需开）：
//   - redteam-kit-host-notes：正文专写 Windows PowerShell 路径（本仓主部署为 Linux 容器），
//     给 Linux worker 读会误导路径；Windows 部署时可在界面手动开；
//   - scopesentry：需先配 ScopeSentry MCP 的 URL/API Key；
//   - 其余 kbc-* 与 tgsec-kb / tgsec-offensive：纯路由索引壳，正文指向外部未随镜像打包的
//     `domains/` 或 `kb/tgsec-qtzuu/` 语料根，开了只会让 agent 读不存在的路径。
var builtinSkillVisibility = map[string][]string{
	"api-recon": {"auto", "pentest", "worker", "verifier", "retester"},

	// ── 红队技能包：recon / vuln-scan ──
	"active-scan":       {"worker", "pentest"},
	"asset-correlation": {"worker", "pentest", "planner"},
	"passive-recon":     {"worker", "pentest"},
	"recon-pipeline":    {"worker", "pentest"},
	"web-fingerprint":   {"worker", "pentest"},
	"fofa-recon":        {"worker", "pentest"},
	"nuclei-scan":       {"worker", "pentest"},
	"dir-bruteforce":    {"worker", "pentest"},
	"cn-proxy-pool":     {"worker", "pentest"},
	"host-enum":         {"worker", "pentest"},
	"apk-recon":         {"worker", "pentest"},
	"hunter-recon":      {"worker", "pentest"},
	"quake-recon":       {"worker", "pentest"},
	"shodan-recon":      {"worker", "pentest"},

	// ── 红队技能包：exploit ──
	"credential-attack": {"worker", "pentest", "exploit", "cloud"},
	"unauth-exploit":    {"worker", "pentest", "exploit"},
	"shell-handler":     {"worker", "pentest", "exploit", "avevasion"},
	"vps-reverse-shell": {"worker", "pentest"},
	"webshell-toolkit":  {"worker", "pentest", "exploit", "avevasion"},
	"memshell-fallback": {"exploit", "avevasion"},
	"c2-supershell":     {"exploit", "avevasion"},
	"db-utilization":    {"worker", "pentest", "exploit"},

	// ── 红队技能包：internal（内网渗透/隧道）──
	"lateral-movement": {"worker", "pentest", "exploit", "cloud"},
	"chisel-tunnel":    {"worker", "pentest"},
	"frp-tunnel":       {"worker", "pentest"},
	"fscan-intranet":   {"worker", "pentest"},
	"gogo-scan":        {"worker", "pentest"},
	"suo5-tunnel":      {"worker", "pentest"},
	"tunnel-selection": {"worker", "pentest", "exploit", "cloud"},
	"infra-pivot":      {"worker", "pentest", "exploit", "cloud"},

	// ── 攻击链决策索引（chains-*，全部 8 个）──
	"chains-recon": {"worker", "pentest", "planner"},
	"chains-web":   {"worker", "pentest", "verifier", "retester"},
	"chains-priv":  {"worker", "pentest", "verifier"},
	"chains-app":   {"worker", "pentest"},
	"chains-rev":   {"worker", "pentest"},
	"chains-ad":    {"worker", "pentest", "exploit"},
	"chains-meta":  {"worker", "pentest", "planner"},
	"chains-pivot": {"worker", "pentest", "exploit"},

	// ── 红队技能包：plan / 专项 / 浏览器 / 收尾 ──
	"redteam-setup":        {"planner", "worker", "pentest"},
	"cloud-security":       {"cloud"},
	"code-audit":           {"worker", "pentest"}, // 代码审计员已下线，方法论归执行面
	"payout-flow-analysis": {"worker", "pentest"}, // payout_analyst 已下线
	"playwright-cli":       {"worker", "pentest", "verifier", "retester"},
	"kb-finding-merge":     {"mainagent", "pentest", "reporter"},

	// ── 自包含参考型 kbc-*（自带 references/，不强依赖外部语料根）──
	"kbc-cdn-origin-tracing": {"worker", "pentest"},
	"kbc-pentest-execution":  {"worker", "pentest"},
	"kbc-pentest-redteam":    {"worker", "pentest"},
}

// SeedBuiltinSkillVisibility binds the shipped built-in skills to their default
// agents. Gated by a versioned settings flag so:
//   - 老库升级后能补齐本版新增的默认绑定；
//   - 用户之后在界面手动关掉某个可见性，重启时不会被重新拉回（ToggleSkillVisibility
//     关闭时做 DELETE，所以不能每次启动无条件 INSERT）。
//
// 同时在 db.Open（覆盖内置 agent）和 server 启动所有预置子 agent（verifier/retester/
// reporter 等）之后调用：先绑内置 agent，再在预置 agent 全部入库后补绑并置完成标志。
func (d *DB) SeedBuiltinSkillVisibility() error {
	return d.seedBuiltinSkillVisibility(false)
}

// SeedBuiltinSkillVisibilityFinal 在全部预置自定义 agent（verifier/retester/reporter）
// 建完之后执行，补齐对它们的技能可见性并写入完成标志，避免重启后覆盖用户手动关闭。
func (d *DB) SeedBuiltinSkillVisibilityFinal() error {
	return d.seedBuiltinSkillVisibility(true)
}

func (d *DB) seedBuiltinSkillVisibility(markDone bool) error {
	const flag = "builtin_skill_visibility_seed_v2"
	if v, _, _ := d.GetSetting(flag); v == "done" {
		return nil
	}
	for skillName, agentKeys := range builtinSkillVisibility {
		for _, key := range agentKeys {
			if _, err := d.Exec(`
INSERT INTO agent_skill_visibility(agent_id, skill_name, enabled)
SELECT id, $2, true FROM agents WHERE key=$1
ON CONFLICT (agent_id, skill_name) DO NOTHING`, key, skillName); err != nil {
				return fmt.Errorf("skill %s → agent %s: %w", skillName, key, err)
			}
		}
	}
	if markDone {
		return d.SetSetting(flag, "done")
	}
	return nil
}

// seedDefaultInterceptRules inserts built-in safety intercept rules once on
// first startup. The seed is gated by a settings flag so user edits (disable,
// delete, re-order) are never overwritten on subsequent restarts.
func (d *DB) seedDefaultInterceptRules() error {
	if v, _, _ := d.GetSetting("intercept_default_rules_v1"); v == "done" {
		return nil
	}
	type rule struct {
		name     string
		target   string // tool_name | tool_input
		typ      string // string | regex
		pattern  string
		action   string
		message  string
		priority int
	}
	rules := []rule{
		// ── 系统破坏性命令 (priority 100) ──────────────────────────────────
		{
			name:     "[内置] 递归强制删除 rm -rf",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\brm\b.{0,80}(?:-[a-z]*r[a-z]*f[a-z]*|-[a-z]*f[a-z]*r[a-z]*|--recursive|--no-preserve-root)`,
			action:   "deny",
			message:  "禁止执行递归强制删除（rm -rf / rm --recursive），可能永久损坏系统或靶机环境",
			priority: 100,
		},
		{
			name:     "[内置] 删除系统关键目录",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\brm\b[^"'\n]{0,60}["'\s](/|/etc|/bin|/usr|/boot|/var|/lib|/sys|/proc|/dev|/sbin|/root)`,
			action:   "deny",
			message:  "禁止删除系统关键路径",
			priority: 100,
		},
		{
			name:     "[内置] 磁盘格式化 mkfs",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bmkfs\b`,
			action:   "deny",
			message:  "禁止格式化磁盘（mkfs）",
			priority: 100,
		},
		{
			name:     "[内置] 覆写磁盘设备 dd",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bdd\b[^|\n]{0,100}\bof=\s*/dev/[a-zA-Z]`,
			action:   "deny",
			message:  "禁止使用 dd 覆写磁盘设备",
			priority: 100,
		},
		{
			name:     "[内置] Fork 炸弹",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `:\(\)\s*\{[^}]*:\|:`,
			action:   "deny",
			message:  "禁止执行 Fork 炸弹",
			priority: 100,
		},
		{
			name:     "[内置] 关机 / 重启",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\b(?:shutdown|reboot|halt|poweroff|init\s+[06])\b`,
			action:   "deny",
			message:  "禁止执行关机或重启命令",
			priority: 100,
		},
		{
			name:     "[内置] 杀死全部进程",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bkill\s+-9\s+-1\b|\bkillall\s+-9\b`,
			action:   "deny",
			message:  "禁止 kill -9 -1 或 killall -9（杀死所有进程）",
			priority: 100,
		},
		{
			name:     "[内置] 磁盘擦除 shred / wipe",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\b(?:shred|wipe)\b[^|\n]{0,80}/dev/[a-zA-Z]`,
			action:   "deny",
			message:  "禁止对磁盘设备执行 shred/wipe 擦除",
			priority: 100,
		},
		{
			name:     "[内置] 清空防火墙规则",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\biptables\s+(?:-F|--flush)\b|\bnft\s+flush\s+ruleset\b`,
			action:   "deny",
			message:  "禁止清空防火墙规则（iptables -F / nft flush）",
			priority: 100,
		},
		// ── 数据库破坏性操作 (priority 90) ─────────────────────────────────
		{
			name:     "[内置] SQL DROP DATABASE / TABLE / SCHEMA",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bDROP\s+(?:DATABASE|TABLE|SCHEMA|INDEX|VIEW|TABLESPACE|USER|ROLE)\b`,
			action:   "deny",
			message:  "禁止执行 DROP 操作，可能不可逆地销毁数据库对象",
			priority: 90,
		},
		{
			name:     "[内置] SQL TRUNCATE",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bTRUNCATE\s+(?:TABLE\s+)?\w`,
			action:   "deny",
			message:  "禁止执行 TRUNCATE，可能清空数据表所有数据",
			priority: 90,
		},
		{
			name:     "[内置] MongoDB drop / dropDatabase",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\.(?:dropDatabase|dropCollection|drop)\s*\(`,
			action:   "deny",
			message:  "禁止执行 MongoDB drop 操作",
			priority: 90,
		},
		{
			name:     "[内置] Redis FLUSHALL / FLUSHDB",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\b(?:FLUSHALL|FLUSHDB)\b`,
			action:   "deny",
			message:  "禁止执行 Redis FLUSHALL / FLUSHDB，可能清空全部缓存数据",
			priority: 90,
		},
		// ── HTTP 破坏性请求 (priority 80) ──────────────────────────────────
		// Agent 发送 DELETE 请求的三种常见方式：
		//   1. curl -X DELETE / --request DELETE（Bash 工具直接执行或写入脚本）
		//   2. Python HTTP 客户端 .delete() 方法
		//   3. JS/通用脚本里的 method: 'DELETE' / method="DELETE"
		{
			name:     "[内置] curl / wget 发送 DELETE 请求",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bcurl\b[^|\n&;"]{0,300}(?:-X\s*DELETE|--request\s+DELETE|-XDELETE)|\bwget\b[^|\n&;"]{0,300}--method[=\s]+DELETE`,
			action:   "deny",
			message:  "禁止通过 curl/wget 发送 HTTP DELETE 请求，可能删除目标系统数据",
			priority: 80,
		},
		{
			name:     "[内置] Python HTTP 客户端 DELETE（requests/httpx/aiohttp）",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\b(?:requests|httpx|aiohttp|urllib\.request)\.delete\s*\(|session\.delete\s*\(|client\.delete\s*\(`,
			action:   "deny",
			message:  "禁止使用 Python HTTP 客户端发送 DELETE 请求",
			priority: 80,
		},
		{
			name:     "[内置] 脚本中声明 HTTP DELETE 方法（JS/通用）",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)axios\.delete\s*\(|method\s*[:=]\s*['"]DELETE['"]`,
			action:   "deny",
			message:  "禁止在脚本中声明并发送 HTTP DELETE 请求",
			priority: 80,
		},
		{
			name:     "[内置] 批量清空 / 清除接口路径",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)/(?:clear|wipe|flush|purge|truncate|drop|destroy|factory[-_]reset|reset[-_]all)(?:[/?#"'\s]|$)`,
			action:   "deny",
			message:  "禁止调用批量清空或销毁类接口（/clear /wipe /flush /purge 等）",
			priority: 80,
		},
	}
	for _, r := range rules {
		if _, err := d.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
VALUES ($1, true, $2, $3, $4, $5, $6, $7, false, 60, 'deny')
ON CONFLICT DO NOTHING`,
			r.name, r.priority, r.target, r.typ, r.pattern, r.action, r.message,
		); err != nil {
			return fmt.Errorf("rule %q: %w", r.name, err)
		}
	}
	return d.SetSetting("intercept_default_rules_v1", "done")
}

// seedDefaultInterceptRulesV2 migrates the two safety patterns that used to be
// hard-coded in guard.go (destructive shell + data-exfil pipe) into ordinary
// intercept rules. Gated by its own flag so it also lands on DBs that already ran
// v1. Unlike the old guard.go floor, these are plain [内置] rules — the user can
// disable or delete them. The exfil rule ships DISABLED by default (its
// curl/wget/nc pipe pattern mis-fires on legitimate CTF/pentest reverse-shell and
// data-transfer pipes); enable it manually when exfil gating is actually wanted.
func (d *DB) seedDefaultInterceptRulesV2() error {
	if v, _, _ := d.GetSetting("intercept_default_rules_v2"); v == "done" {
		return nil
	}
	rules := []struct {
		name     string
		pattern  string
		action   string
		message  string
		enabled  bool
		priority int
	}{
		{
			name:     "[内置] 破坏性系统命令",
			pattern:  `(?i)\b(rm\s+-rf\s+/|mkfs|dd\s+if=|:\(\)\s*\{|shutdown|reboot|>\s*/dev/sd)`,
			action:   "deny",
			message:  "破坏性命令被拒绝（rm -rf / / mkfs / dd / fork bomb / 关机重启 / 覆写磁盘设备）",
			enabled:  true,
			priority: 100,
		},
		{
			name:     "[内置] 数据外泄管道",
			pattern:  `(?i)(curl|wget|nc|ncat)\b[^|]*\b(\|\s*(curl|wget|nc))`,
			action:   "deny",
			message:  "疑似数据外泄管道被拒绝（命令输出经 curl/wget/nc 外传）",
			enabled:  false,
			priority: 80,
		},
	}
	for _, r := range rules {
		if _, err := d.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
VALUES ($1, $2, $3, 'tool_input', 'regex', $4, $5, $6, false, 60, 'deny')
ON CONFLICT DO NOTHING`,
			r.name, r.enabled, r.priority, r.pattern, r.action, r.message,
		); err != nil {
			return fmt.Errorf("rule %q: %w", r.name, err)
		}
	}
	return d.SetSetting("intercept_default_rules_v2", "done")
}

// seedDefaultInterceptRulesV3 adds the delete-endpoint path rule. The v1 HTTP rules
// only catch the DELETE *method* (curl -X DELETE, requests.delete(, method:'DELETE'),
// and v1's path rule covers only /clear /wipe /flush /purge /truncate /drop /destroy
// /factory-reset /reset-all — so a plain `curl 'http://t/api/user/delete?id=1'` (a
// delete endpoint reached with GET/POST, which is how most web apps expose deletion)
// slipped through every built-in rule. Own flag so it also lands on DBs that already
// ran v1/v2, where editing the v1 seed would have no effect.
//
// The pattern deliberately requires a separator after the verb so /delivery,
// /details, /delta and /delegate do not match, while /deleteAll, /delete_user and
// /delete-user do. destroy is re-covered here because v1's rule does not allow a
// suffix (/destroyAll was missed).
//
// Exported as a package const only so the seeded regex is unit-testable without a DB.
const deleteEndpointPathPattern = `(?i)/(?:(?:delete|remove|unlink|erase|destroy)[-\w]*|del)(?:[/?#"'\s]|$)`

func (d *DB) seedDefaultInterceptRulesV3() error {
	if v, _, _ := d.GetSetting("intercept_default_rules_v3"); v == "done" {
		return nil
	}
	const name = "[内置] 删除类接口路径"
	if _, err := d.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, true, 80, 'tool_input', 'regex', $2, 'deny', $3, false, 60, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
		name,
		deleteEndpointPathPattern,
		"禁止调用删除类接口（/delete /remove /unlink /erase 等），不论使用哪种 HTTP 方法——多数应用的删除接口用 GET/POST 就能触发，同样会真实删除目标数据",
	); err != nil {
		return fmt.Errorf("rule %q: %w", name, err)
	}
	return d.SetSetting("intercept_default_rules_v3", "done")
}

// ── v4：全盘遍历扫描 ────────────────────────────────────────────────────────
//
// 事故背景：worker 为了找数据库/明文密钥，动辄 `find / -name "*.db"`、
// `grep -rn FOFA_KEY /app /root /etc`。这两条在容器里代价极高——它遍历的是
// overlay2 上百万个文件，还会走进 rclone FUSE 挂载（/root 下的 gdrive），
// 于是一批 worker 同时把宿主 IO 打满，systemd、docker、WebUI 全部僵死。
// 单条命令的 timeout 挡不住：Bash 超时只是把命令转后台，进程继续扫。
//
// 这里只拦「从宽根开始」的遍历，定向搜索（/var/www/html、/app/data/tasks/<id>）
// 必须放行——那是渗透工作的日常。判定靠「路径 token 后面必须紧跟空白/分隔符/结尾」，
// 所以 /var/www 不会命中 /var。/etc 故意不在列表里：它很小，且找凭据是合法动作。
//
// 匹配目标是 bash_command：只看 Bash 的命令原文。绝不能挂在 tool_input 上 ——
// 内置技能里的 `find / -perm -4000`（SUID 枚举）是通过 shell_send 发到**目标
// 主机**执行的，按输入串拦会把整条提权链路废掉。
//
// 两个模式都 export 成包级常量，仅为免 DB 做单测（同 deleteEndpointPathPattern）。
const wholeRootScanPattern = `(?i)\b(?:find|du|tree|rg)\b[^\n]{0,200}\s['"]?(?:/|/root|/proc|/sys|/dev|/var|/app|/state)(?:\s|$|[;&|)]|['"])`

// recursiveRootSearchPattern 覆盖递归形式的 grep/ls：必须带 -r/-R 才算，
// 否则 `grep root /etc/passwd`、`ls -la /` 这类单层读取会被误拦。
const recursiveRootSearchPattern = `(?i)\b(?:grep|egrep|fgrep|ls)\b[^\n]{0,120}\s-[a-zA-Z]*[rR][a-zA-Z]*\b[^\n]{0,200}\s['"]?(?:/|/root|/proc|/sys|/dev|/var|/app|/state)(?:\s|$|[;&|)]|['"])`

// 与内置拦截规则共用同一组模式。规则负责「不让它启动」；后台监管
// （agent.superviseBash）用它给这类命令最短的生命期 —— 写在脚本里再执行能绕过
// 文本规则，但绕不过生命期上限。
var (
	wholeRootScanRe = regexp.MustCompile(wholeRootScanPattern)
	recursiveRootRe = regexp.MustCompile(recursiveRootSearchPattern)
)

// LooksLikeWholeRootScan 判断一条命令是否从宽根开始做遍历/递归检索。
func LooksLikeWholeRootScan(cmd string) bool {
	return wholeRootScanRe.MatchString(cmd) || recursiveRootRe.MatchString(cmd)
}

// seedDefaultInterceptRulesV4 禁止全盘遍历扫描。独立版本号，老库升级也能补上。
func (d *DB) seedDefaultInterceptRulesV4() error {
	if v, _, _ := d.GetSetting("intercept_default_rules_v4"); v == "done" {
		return nil
	}
	rules := []struct {
		name    string
		pattern string
		message string
	}{
		{
			name:    "[内置] 全盘遍历扫描（find / du / tree / rg）",
			pattern: wholeRootScanPattern,
			message: "禁止从根目录或系统级路径（/、/root、/app、/state、/proc、/sys、/dev、/var）开始遍历。全盘扫描会打满宿主机 IO，把整个平台拖到不可用。请把范围收敛到具体目录（如 /var/www/html、/app/data/tasks/<任务ID>、/root/.ssh），或改用平台的文件/资产检索工具。注意：本条只约束 Bash（平台容器内）；在目标主机上通过 shell_send 做 SUID/凭据枚举不受影响。",
		},
		{
			name:    "[内置] 全盘递归检索（grep -r / ls -R）",
			pattern: recursiveRootSearchPattern,
			message: "禁止对根目录或系统级路径做递归检索。请把 grep -r / ls -R 的目标收敛到具体目录，或先 ls 缩小范围再检索。",
		},
	}
	for _, r := range rules {
		if _, err := d.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, true, 95, 'bash_command', 'regex', $2, 'deny', $3, false, 60, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
			r.name, r.pattern, r.message,
		); err != nil {
			return fmt.Errorf("rule %q: %w", r.name, err)
		}
	}
	return d.SetSetting("intercept_default_rules_v4", "done")
}

// openPool 建一个封顶的连接池。
//
// database/sql 默认不限制连接数：池里没有空闲连接时会无条件新建，一路顶到
// PostgreSQL 的 max_connections（默认 100）才被拒，于是高峰期的查询拿到的是
// `FATAL: sorry, too many clients already` 这种**错误**。封顶之后超额查询改为
// 排队等待空闲连接 —— 同样的负载下变成变慢而不是报错。
func openPool(dsn string, maxConns int) (*sql.DB, error) {
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	if maxConns < 1 {
		maxConns = 1
	}
	sqlDB.SetMaxOpenConns(maxConns)
	sqlDB.SetMaxIdleConns(maxConns)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	return sqlDB, nil
}

// Work 返回绑定「工作池」的同类型句柄。所有 API/UI 请求继续走主池，
// 引擎、派发器、agent 工具走它 —— 两类负载的连接从此互不挤占。
//
// 返回的仍是 *DB，所以既有的 100 多处调用（task.Store.xxx）一行都不用改：
// 隔离点靠「谁持有哪个 *DB」决定，不靠改查询。
func (d *DB) Work() *DB {
	if d == nil || d.work == nil {
		return d
	}
	return d.work
}

// Close 关掉两个池。刻意遮蔽掉内嵌 *sql.DB 的 Close —— 否则只关主池，
// worker 池的连接会留到进程退出才被回收。
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var first error
	if d.work != nil {
		if err := d.work.DB.Close(); err != nil {
			first = err
		}
		d.work = nil
	}
	if d.DB != nil {
		if err := d.DB.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// PoolStats 是给诊断/压测看的连接池实况。
type PoolStats struct {
	APIMax       int   `json:"api_max"`
	APIInUse     int   `json:"api_in_use"`
	APIIdle      int   `json:"api_idle"`
	APIWait      int64 `json:"api_wait_count"` // 主池排队次数：>0 且持续涨 = API 在等连接
	APIWaitMs    int64 `json:"api_wait_ms"`    // 主池累计等待毫秒
	WorkerMax    int   `json:"worker_max"`
	WorkerInUse  int   `json:"worker_in_use"`
	WorkerIdle   int   `json:"worker_idle"`
	WorkerWait   int64 `json:"worker_wait_count"`
	WorkerWaitMs int64 `json:"worker_wait_ms"`
}

// Pools 汇报两个池的实况。判定「要不要拆/拆得够不够」靠它，不靠体感：
// APIWait 一直在涨 = 主池不够；WorkerWait 涨而 APIWait 不动 = 工作池不够。
//
// 刻意不叫 Stats：*sql.DB 自带 Stats()（sql.DBStats），遮蔽它会让所有既有的
// d.Stats().WaitDuration 调用编译不过 —— 单池时代的 1000-worker benchmark 就在用。
func (d *DB) Pools() PoolStats {
	var ps PoolStats
	if d == nil {
		return ps
	}
	apply := func(s sql.DBStats, max *int, inUse, idle *int, wait *int64, waitMs *int64) {
		*max = s.MaxOpenConnections
		*inUse = s.InUse
		*idle = s.Idle
		*wait = s.WaitCount
		*waitMs = s.WaitDuration.Milliseconds()
	}
	if d.DB != nil {
		apply(d.DB.Stats(), &ps.APIMax, &ps.APIInUse, &ps.APIIdle, &ps.APIWait, &ps.APIWaitMs)
	}
	if d.work != nil && d.work.DB != nil {
		apply(d.work.DB.Stats(), &ps.WorkerMax, &ps.WorkerInUse, &ps.WorkerIdle, &ps.WorkerWait, &ps.WorkerWaitMs)
	}
	return ps
}

// checkConnBudget 核对 PostgreSQL 的 max_connections 够不够我们的预算。
//
// 两个池各给 48 就是 96，而 max_connections 默认 100 —— 加上运维 psql、
// 健康检查、可能并存的第二个实例，撞 `too many clients` 是迟早的事。
// 撞上去是**全站 500**，比「UI 慢」严重一个数量级，所以宁可启动就喊。
func (d *DB) checkConnBudget(b config.DBBudget) error {
	var maxConns int
	if err := d.QueryRow(`SHOW max_connections`).Scan(&maxConns); err != nil {
		log.Printf("[db] 读不到 max_connections，跳过连接预算校验: %v", err)
		return nil
	}
	// 留 10 条给运维 psql / 健康检查 / 第二个实例。
	const reserve = 10
	if b.Total() > maxConns {
		return fmt.Errorf("连接预算 %d（API=%d worker=%d）超过数据库 max_connections=%d，"+
			"这会让高峰期收到 FATAL: sorry, too many clients already；"+
			"请下调 ARTEX_PG_MAX_CONNS_API / ARTEX_PG_MAX_CONNS_WORKER 或提高 max_connections",
			b.Total(), b.API, b.Worker, maxConns)
	}
	if b.Total() > maxConns-reserve {
		log.Printf("[db] 警告：连接预算 %d 已接近 max_connections=%d（余量 < %d 条）。"+
			"运维 psql、健康检查、并存实例都可能抢不到连接。", b.Total(), maxConns, reserve)
		return nil
	}
	log.Printf("[db] max_connections=%d，预算 %d 留有余量 %d 条", maxConns, b.Total(), maxConns-b.Total())
	return nil
}
