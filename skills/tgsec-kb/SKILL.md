---
name: tgsec-kb
description: 需要安全知识、攻击面方法论、实战案例、payload 与字典时调用该 skill（TGSEC 知识库路由与检索）。
---

# TGSEC 知识库（tgsec-kb）

吸收自 `lanyz1/TGSEC-Qtzuu`：**按攻击面组织的授权安全知识库**，30 个域、2.3 万个文件。
本 skill 是它的**路由与检索层**——不要靠翻目录找弹药，先路由再下钻。

## 位置（Agent 必读）

| 项 | 路径 |
| --- | --- |
| 知识库根 | `kb/tgsec-qtzuu/`（本机绝对路径：`C:\Users\Administrator\Desktop\ARTEX-main\kb\tgsec-qtzuu`） |
| 检索脚本 | `skills/tgsec-kb/scripts/kb_search.py` |
| 路由表（机器可读） | `skills/tgsec-kb/routing.json`（由 `scripts/build_routing.py` 从 ROUTING.md/MASTER.md 提炼，55 条路由） |
| 自定义工具 | `tgsec_kb`（路由/检索/读文件）、`tgsec_case_ledger`（案件账本） |

知识库根可用环境变量 `TGSEC_KB_ROOT` 覆盖（换机器、知识库放别处时用）。

## 三步用法

```bash
# 1) 路由：把任务原话丢进去，拿到该读的域/文件（✓ 存在 / ✗ 缺失）
python skills/tgsec-kb/scripts/kb_search.py --route "客户后台登录接口 SQL 注入 怎么打"

# 2) 检索：全库或限定域，给文件名 + 行号 + 片段
python skills/tgsec-kb/scripts/kb_search.py --search "Comment2Shell" --limit 8
python skills/tgsec-kb/scripts/kb_search.py --search "BOLA" --domain api-security --limit 10

# 3) 读文件（路径一律相对知识库根；支持行范围，别整篇灌进上下文）
python skills/tgsec-kb/scripts/kb_search.py --read "domains/CASE-INDEX.md" --lines 1-80
python skills/tgsec-kb/scripts/kb_search.py --stats        # 域统计（先看规模再决定读哪）
```

工具形态等价调用：`tgsec_kb(mode=route|search|read|stats, query=…, path=…, domain=…, limit=…)`。

## 固定阅读顺序（不要跳）

1. `MASTER.md` 主题矩阵 → 定攻击面
2. `domains/CASE-INDEX.md` → **查同类实战案例（必做，至少 1 篇）**
3. `domains/<面>/README.md` → 域索引
4. 同域优先序：`case-lessons/` → `playbook-6000/` → `hunter-6000/` → `src-methods/` → 其它
5. `ROUTING.md` 关键词表兜底（路由脚本已消费它，脚本没命中时人工读表）

## 业务系统的默认作战序（重要）

面对**业务系统**（登录、后台、支付、钱包、卡密、博彩代收），不要上来就喷 SQLi：

```
真假分离侦察 → 身份层/会话加密（session-crypto-identity-layer）→
正逻辑登录/权限  ∥  反逻辑 A1–A6（anti-logic-layout）→
支付/收款 Crown 面（payment-config-crown-surface）→ 同类 case-lessons
```

依据：`domains/recon/true-false-separation-recon.md`、`domains/auth-security/session-crypto-identity-layer.md`、
`domains/redteam-framework/{anti-logic-layout,identity-antilogic-playbook}.md`、
`domains/business-logic/payment-config-crown-surface.md`。

## 随包的手法分册与工具（在本 skill 的知识库里）

| 资源 | 路径 |
| --- | --- |
| 手法分册 22 册 | `.claude/skills/pentest-redteam/techniques/`（web 66KB / recon 27KB / ad 37KB / evasion 29KB / code-audit 38KB …） |
| 脚本工具 29 个 | `.claude/skills/pentest-redteam/scripts/tools/`（sqli_detector / xss_detector / idor_scanner / jwt_attack / subdomain_enum / port_scanner / waf_detect / chain_scan …） |
| payload 库 | `.claude/skills/pentest-redteam/scripts/payloads/`（sql-inj.md / xxe.md / xss / lfi / rce / ssrf / reverse-shell） |
| 字典 | `.claude/skills/pentest-redteam/scripts/dic/`（password-top1000 / username-top10000 / 拼音姓名 14k / 端口默认口令 / 设备默认口令） |
| 案件账本 | `.claude/skills/pentest-redteam/scripts/case_ledger.py`（+ 工具 `tgsec_case_ledger`） |
| 15 册自带技能 | `.claude/skills/`（cdn-origin-tracing · reverse-skill · pentest-execution · 0day-exploit-library · gambling-platform-pentest · web-sec · hack-skills · black-cat-redteam · secatlas …） |

工具按**需**调用，别把它们当"扫一遍就有洞"的证据源：扫描器输出 ≠ 已确认漏洞。

## 边界与纪律（Agent 必读）

- **授权先行**：仅对用户声明的范围（自有资产 / 书面授权 / SRV·SRC / BugBounty / CTF 靶场）执行；不扩大到未点名资产，不擅自打公网。
- **结论可复现**：`observation → reproduction → impact` 三段齐了才算发现；未验证的扫描结果标"待确认"，不得写成正式漏洞。
- **脱敏**：报告与日志里的 Token / 密钥 / 口令 / 真实手机号 / 超额 PII 一律 `[REDACTED]`；**原文全文不入库**，只沉淀提炼层。
- **失败换轴**：同一手法两次无效就换面（静态↔动态、正逻辑↔反逻辑、Web↔移动↔身份层），不要同参数重试。
- **不要猜**：域不确定就读 `MASTER.md` 主题矩阵，别硬塞。

## 维护

知识库更新（重新拉取上游仓库）后，重跑一次路由提炼即可：

```bash
python skills/tgsec-kb/scripts/build_routing.py
```

## 人类可读入口（TGSEC-Qtzuu 仓库自带）

- `kb/tgsec-qtzuu/START.md` —— 小白 3 步上手
- `kb/tgsec-qtzuu/ROUTING.md` —— 关键词 → 文件路径（AI 查表用）
- `kb/tgsec-qtzuu/MASTER.md` —— 域导航
- `kb/tgsec-qtzuu/RULES.md` —— 知识库通用规则

新内容吸收后跑一次 `python skills/tgsec-kb/scripts/build_routing.py` 重建路由索引。
