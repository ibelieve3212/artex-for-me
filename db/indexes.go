package db

import (
	"context"
	"fmt"
	"log"
	"time"
)

// 热路径索引：不在 schema.sql 里建。
//
// 为什么单独走一条路：schema.sql 是在启动事务里跑的，而 `CREATE INDEX`（不带
// CONCURRENTLY）会拿 ACCESS EXCLUSIVE 锁把整张表锁到建完为止 —— 表一大，重启
// 就等于把所有任务卡死几十秒到几分钟。CONCURRENTLY 又不能跑在事务里，所以只能
// 等服务起来之后单独跑。
//
// 代价：第一次启动时这些索引不存在，前几分钟的查询会慢一点；建完之后就一直在了。
// 索引本身幂等（IF NOT EXISTS），每次启动都跑一遍也不会重建。
type hotPathIndex struct {
	name string
	ddl  string // 必须是合法的 CREATE INDEX CONCURRENTLY ... IF NOT EXISTS
}

var hotPathIndexes = []hotPathIndex{
	{
		// RecentNodes: WHERE exploration_id=$1 ORDER BY id LIMIT n
		//
		// 没有这个索引时，计划是「Bitmap Index Scan(exploration_id) + 全量 Sort」：
		// 把该探索图的所有节点（含 payload 大字段）全部读进内存再排。实测 623 行的
		// 图就要 16.6ms / 487 buffers，4883 行的图到 63ms。带上 id 之后变成普通
		// index scan，取够 LIMIT 就停，与实际节点数无关。
		name: "idx_expnodes_exp_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_expnodes_exp_id
ON exploration_nodes(exploration_id, id)`,
	},
	{
		// Frontier: WHERE exploration_id=$1 AND kind='intent' AND state='open'
		//          ORDER BY priority DESC, id
		//
		// 原索引只建到 priority。优先级只有几个不同值时，增量排序要把最高优先级
		// 那一整组行扫完再按 id 排；1000 worker 同时拉 frontier 时这是极端热点。
		// 带上 id 之后整个查询是干净的 index scan，取前 N 条即停。
		name: "idx_expnodes_frontier_ord",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_expnodes_frontier_ord
ON exploration_nodes(exploration_id, priority DESC, id)
WHERE kind='intent' AND state='open'`,
	},
	{
		// activity 的时间序分页：WHERE exploration_id=$1 ORDER BY id DESC LIMIT n
		// idx_act_node 只覆盖 node_id，按 exploration 分页要靠 idx_act_since 再排。
		name: "idx_act_exp_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_act_exp_id
ON activity(exploration_id, id DESC)`,
	},
	{
		// activity.tool_use_id 自连接（ListCommands / ToolStats / NewToolCallsSince / GetInterceptExecution）
		name: "idx_act_tool_use_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_act_tool_use_id
ON activity(tool_use_id) WHERE tool_use_id IS NOT NULL`,
	},
	{
		// exploration_nodes 按 exploration_id + kind + state 聚合与 running 意图计数
		name: "idx_expnodes_running_intent",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_expnodes_running_intent
ON exploration_nodes(exploration_id) WHERE kind='intent' AND state='running'`,
	},
	{
		// findings 按 node_id 反查与删除（FindingIDByNodeID / CancelIntent）
		name: "idx_findings_node_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_findings_node_id
ON findings(node_id) WHERE node_id IS NOT NULL`,
	},
	{
		// task_scope 按 task_id 查范围（ScopeOverview / baseScopes / ListTaskScopeWithSources）
		name: "idx_task_scope_task_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_task_scope_task_id
ON task_scope(task_id)`,
	},
	{
		// llm_records 按 task_id 查/删
		name: "idx_llm_records_task_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_llm_records_task_id
ON llm_records(task_id) WHERE task_id IS NOT NULL`,
	},
	{
		// activity.node_id 外键 ON DELETE SET NULL：删除单个意图节点时 PG 要按 node_id
		// 找引用行；没有这个索引只能扫整张 activity（百万行级）。任务级删除走
		// exploration_id 索引，这条覆盖 CancelIntent / SoftDelete 等单节点路径。
		name: "idx_act_node_id",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_act_node_id
ON activity(node_id) WHERE node_id IS NOT NULL`,
	},
	{
		// notification_deliveries 按 sent_at 统计当日投递
		name: "idx_notif_deliveries_sent_at",
		ddl: `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_notif_deliveries_sent_at
ON notification_deliveries(sent_at DESC)`,
	},
}

// deadIndexes：已确认没人用、但老库里一定存在的索引。
//
// 它们原来写在 schema.sql / llm_usage.go 的建表语句里，每个库都有。实测
// idx_scan=0：唯一按这些列查询的是任务归档/恢复路径（低频），却要为每次写入
// 付维护代价 —— 高频表（llm_usage 26 万行、server_logs 15 万行）尤其明显。
//
// 建表语句里已经不再创建它们，但已经部署过的库不会自己消失，所以启动后按名字
// 清一遍。用 CONCURRENTLY：不锁表，业务无感。
var deadIndexes = []struct {
	name string
	why  string
}{
	{"idx_skill_docs_trgm", "22MB，代码里没有任何 ILIKE/相似度查询会走它"},
	{"idx_llm_usage_task", "只在任务归档时按 task_id 查，平时 0 次使用"},
	{"idx_llm_usage_model", "与 idx_llm_usage_task 前缀重复，0 次使用"},
	{"idx_llm_usage_exp", "只在任务归档时按 exploration_id 查，0 次使用"},
	{"idx_tool_usage_task", "只在任务归档时按 task_id 查，0 次使用"},
	{"idx_tool_usage_tool", "19MB，线上实测 idx_scan=0，ToolUsageCounts 按 tool_key 全表聚合不走它"},
	{"idx_act_since", "71MB，与 idx_act_exp_id(exploration_id, id DESC) 完全重复（B-Tree 天然支持正倒序双向扫描）"},
	{"idx_server_logs_id", "server_logs_pkey(id) 已覆盖，DESC 方向不需要第二个索引"},
}

// EnsureHotPathIndexes 在后台建热路径索引。非阻塞，启动流程不用等它。
//
// 用独立的连接（不是连接池里的）：CONCURRENTLY 建索引期间如果被取消，会留下
// INVALID 索引，必须有人清理。这里先扫一遍无效索引并删掉，再建。
func (d *DB) EnsureHotPathIndexes(ctx context.Context) {
	go func() {
		// 启动瞬间正在灌 schema / seed，让它先跑完，避免抢连接。
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
		if ctx.Err() != nil {
			return
		}
		d.dropInvalidIndexes(ctx)
		for _, idx := range hotPathIndexes {
			if ctx.Err() != nil {
				return
			}
			if d.indexExists(ctx, idx.name) {
				continue
			}
			start := time.Now()
			// CONCURRENTLY 不能用事务，用 Exec 直接发一条（database/sql 不开事务时
			// 就是单语句，可以跑 CONCURRENTLY）。
			if _, err := d.ExecContext(ctx, idx.ddl); err != nil {
				log.Printf("[indexes] 建 %s 失败（不影响运行，下次启动重试）: %v", idx.name, err)
				continue
			}
			log.Printf("[indexes] 已建 %s（%s）", idx.name, time.Since(start).Round(time.Millisecond))
		}
		// 先确保新热路径索引（如 idx_act_exp_id）已就绪，再删被其取代的冗余索引（如 idx_act_since）。
		d.dropDeadIndexes(ctx)
	}()
}

// dropDeadIndexes 清掉历史上建过、现在已经证明没人用的索引。
// 幂等：不存在就跳过，失败下次启动再来。
func (d *DB) dropDeadIndexes(ctx context.Context) {
	for _, idx := range deadIndexes {
		if ctx.Err() != nil {
			return
		}
		if !d.indexExists(ctx, idx.name) {
			continue
		}
		start := time.Now()
		if _, err := d.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %q`, idx.name)); err != nil {
			log.Printf("[indexes] 删除废弃索引 %s 失败（不影响运行，下次启动重试）: %v", idx.name, err)
			continue
		}
		log.Printf("[indexes] 已删废弃索引 %s（%s）：%s", idx.name, time.Since(start).Round(time.Millisecond), idx.why)
	}
}

func (d *DB) indexExists(ctx context.Context, name string) bool {
	var ok bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
WHERE c.relname=$1 AND i.indisvalid)`, name).Scan(&ok)
	return err == nil && ok
}

// dropInvalidIndexes 清掉上次 CONCURRENTLY 被中断留下的 INVALID 索引。
// 这种索引不但不被使用，还会让每次写入都为它付代价。
func (d *DB) dropInvalidIndexes(ctx context.Context) {
	rows, err := d.QueryContext(ctx, `SELECT c.relname
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
WHERE NOT i.indisvalid`)
	if err != nil {
		return
	}
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	_ = rows.Close()
	for _, n := range names {
		if _, err := d.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %q`, n)); err != nil {
			log.Printf("[indexes] 删除失效索引 %s 失败: %v", n, err)
			continue
		}
		log.Printf("[indexes] 已删除失效索引 %s", n)
	}
}
