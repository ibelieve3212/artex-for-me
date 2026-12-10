---
name: kb-finding-merge
description: 任务完成后的收尾合并：把同资产/同系统/同根因的重复漏洞合并成一条，保留幸存者 finding_id，合并后只升不降地重新定级，其余软删为 duplicate，并落合并台账。
allowed-tools: Read,Grep,Glob,Bash,list_task_findings,get_task_node_detail,get_finding_traffic,update_finding_report
---

# kb-finding-merge（收尾合并 / Finding Merge）

## 什么时候用
- 任务被判定"目标已达成 / 已完成"后（`on_goal_met` 触发或用户要求收尾）；
- 同一目标跑出多条**同根因**漏洞（同一资产、同一漏洞类型、同一条利用链的不同表述）；
- 用户说"去重""合并""清理重复漏洞""能不能升危"。

## 判定原则（先想清楚，再动手）
1. **同一根因才算重复**：同一资产 + 同一漏洞类型（vulnclass）+ 同一触发点/同一条利用链。
   - 同一资产不同参数的 SQLi → 可并（同一注入点另一处若利用方式一致也并）；
   - 同一漏洞的不同表述（"XX 未授权访问" vs "XX 接口可未授权读取"）→ 并；
   - 两个独立系统/两个独立入口 → **不并**（哪怕类型相同）。
2. **幸存者选取**：级别最高 → finding_id 最小（保留它，流量绑定与报告链接都不丢）。
3. **合并后重新定级：只升不降**。簇内最高级别作为合并后级别；如果合并后的证据链使危害更大（例如单独的信息泄露 + 可组合成 RCE），可以升；**不允许为了好看降级**。
4. 不确定就**不合并**，并在台账里写明"存疑未并"。

## 执行步骤
1. `list_task_findings` 拉本任务全部 finding（含 id / 名称 / 级别 / 状态 / 资产 / 类型）。
2. 逐条 `get_task_node_detail` + `get_finding_traffic` 读全证据（不要只看标题就判重复）。
3. 按 (资产, vulnclass, 根因核心词) 聚类。
4. 每簇选幸存者 → 幸存者级别取簇内最高（用 `update_finding_report` 更新级别，只升）。
5. 其余成员软删：状态置 `duplicate`（不物理删除）。
6. 把被合并条的流量/证据要点**补充写进幸存者的报告**（避免证据丢失）。
7. 落台账：簇数 / 幸存者 id / 被合并 id / 级别变化 / 存疑未并项。

## 一键脚本（平台自带工具）
```bash
# 只看方案不落库
python scripts/finding-consolidate.py --task <任务号> --dry-run
# 真跑（合并 + 只升不降地重定级 + 写 _合并台账.md）
python scripts/finding-consolidate.py --task <任务号>
```
凭据走环境变量：`TGSEC_USER` / `TGSEC_PASS`。

## 输出格式（汇报给用户）
```
合并结果：3 簇 / 合并 5 条
- 簇1 资产 A + 未授权访问：#12 幸存（medium→high 升危），#18/#21 已软删
- 簇2 资产 B + SQL 注入：#9 幸存（保持 high），#14 已软删
- 存疑未并：资产 C 的两条信息泄露（根因不同）
台账：_合并台账.md
```

## 红线
- 只动**本任务**的 finding，不碰其它任务；
- 不物理删除（一律 `duplicate` 软删）；
- 级别只升不降；
- 不臆造未验证的漏洞补齐"看起来完整"的报告。
