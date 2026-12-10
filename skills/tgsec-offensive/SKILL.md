---
name: tgsec-offensive
description: 需要调用实战手法分册、脚本工具、payload 与字典，或需要按证据链记录案件时调用该 skill。
---

# TGSEC 攻防工具台（tgsec-offensive）

吸收自 `lanyz1/TGSEC-Qtzuu` 的 `.claude/skills/pentest-redteam/`：**22 册手法分册 + 29 个脚本工具 + payload 库 + 字典 + 案件账本**。
知识层走 `tgsec-kb`（路由到 `domains/`），本 skill 管**动手那一层**。

根目录（本机绝对路径）：

```
C:\Users\Administrator\Desktop\ARTEX-main\kb\tgsec-qtzuu\.claude\skills\pentest-redteam\
```

## 一、手法分册（先读，再动手）

```
techniques/web.md            66 KB   Web 注入/绕过/链式利用
techniques/recon.md          27 KB   侦察：真假分离、子域、指纹、JS 提取
techniques/ad.md             37 KB   域渗透：Kerberos/ACL/ADCS/横向
techniques/code-audit.md     38 KB   白盒审计：输入面 → 数据流 → 危险汇聚点
techniques/evasion.md        29 KB   免杀与对抗：载荷、加载器、EDR
techniques/realworld-patterns.md 60 KB  真实世界打法模式
techniques/auth-modern.md · auth 面：JWT/OAuth/会话
techniques/cloud.md · cloud-cn.md  云与国内云
techniques/database.md · network-services.md · pwn.md · reversing.md
techniques/ai-llm.md · telegram.md · social-engineering.md · blockchain.md
techniques/cracking.md · crypto-attacks.md · forensic.md · product.md · cn-frameworks.md
```

用法：`python skills/tgsec-kb/scripts/kb_search.py --read ".claude/skills/pentest-redteam/techniques/web.md" --lines 1-120`
（一次只读需要的段落，别整册灌进上下文。）

## 二、脚本工具 29 个（按需调用，输出≠结论）

```bash
T="kb/tgsec-qtzuu/.claude/skills/pentest-redteam/scripts/tools"

python $T/sqli_detector.py   -u "http://target/item?id=1" -p "id=FUZZ" [--waf]   # 报错/布尔/时间盲注
python $T/xss_detector.py    -u "http://target/search?q=1"                      # 反射 XSS 探测
python $T/ssrf_probe.py      -u "http://target/fetch?url=..."                   # SSRF 探测
python $T/idor_scanner.py                                                        # IDOR / 越权
python $T/jwt_attack.py      -t "<JWT>" -m none|kid|brute|alg [-w 字典]           # JWT 四类攻击
python $T/subdomain_enum.py  -d example.com [-w 前缀字典] [-t 线程]               # CT日志+字典+泛解析校验
python $T/port_scanner.py · waf_detect.py · cms_fingerprint.py · crt_find.py
python $T/dir_brute.py · js_endpoints.py · email_hunter.py · whois_lookup.py
python $T/s3_bucket_enum.py · redis_exploit.py · password_spray.py
python $T/chain_scan.py + chain_verify.py    # 攻击链扫描/校验（成对用）
python $T/run_component_vulnerability_scan.py  # 组件/版本 → 已知洞（配合知识库 0day 域）
python $T/cache_poison_detector.py · binary_scan.py · linpeas_light.py
python $T/kerberoast_prep.py · hash_id.py · ctf_decode.py · url_phish_check.py
python $T/wordlist_gen.py · subdomain_enum.py · port_scanner.py
```

每个都支持 `--help`；先看参数再跑。**扫描器命中一律标"待确认"，需人工复现后才写成发现。**

## 三、payload 与字典

```
scripts/payloads/sql-inj.md · xxe.md
scripts/payloads/{xss,lfi,rce,ssrf,reverse-shell}/     # 分类 payload 文件
scripts/payloads/hpp.txt · payload-blind.txt · payload-mysql/mssql/oracle.txt
scripts/dic/password-top1000.txt · username-top10000.txt
scripts/dic/port/<service>/{user,pass}.txt             # mysql/oracle/rdp/redis/ssh/…
scripts/dic/device-default/                            # 安全设备/OA 默认口令
scripts/dic/username/pinyin/                           # 拼音姓名（14k 全名等）
```

## 四、案件账本（证据链，长任务强烈建议）

**实测契约**（append-only、ID 唯一、证据载体文件必须真实存在 —— 虚构路径会被直接拒收）：

```bash
L="kb/tgsec-qtzuu/.claude/skills/pentest-redteam/scripts/case_ledger.py"

# 0) 先落证据文件（artifact 必须是案件目录下真实存在的文件）
mkdir -p <案件目录>/raw && 把响应/截图/工具输出写进去

# 1) 立假设：--id --claim --scope --disprove-if 全部必填
python $L hypothesis <案件目录> --id H1 \
  --claim "登录接口 id 参数存在布尔盲注" \
  --scope "https://target/api/login" \
  --disprove-if "1 and 1=1 与 1 and 1=2 的响应时间与内容一致"

# 2) 记证据：--id --hypothesis --artifact --summary --role --effect（缺文件直接报 artifact does not exist）
python $L evidence <案件目录> --id E1 --hypothesis H1 \
  --artifact raw/login-id-1.txt --summary "id=1 正常返回，无报错" \
  --role observation --effect context
python $L evidence <案件目录> --id E2 --hypothesis H1 \
  --artifact raw/timing-run.txt --summary "1 and 1=1 约 310ms；1 and 1=2 约 4.2s，三次一致" \
  --role reproduction --effect supports
python $L evidence <案件目录> --id E3 --hypothesis H1 \
  --artifact raw/db-extract.txt --summary "可盲注提取 users 表口令哈希" \
  --role impact --effect supports

# 3) 下结论：--id --hypothesis --reason --status --evidence <证据ID…>
python $L verdict <案件目录> --id V1 --hypothesis H1 \
  --reason "双盲取样稳定、复现三次一致，且已提取数据证明可读库" \
  --status confirmed --evidence E1 E2 E3

# 4) 自查 / 渲染黑板
python $L verify <案件目录> --report        # REPORT gate: PASS (N records)
python $L context <案件目录> --plain
```

黑板会随每次追加告诉你**还缺什么角色**（实测：加完观察 → `缺失：复现、影响`；加完复现 → `缺失：影响`；加完影响 → `缺失：无`），
只有观察·复现·影响三角齐了才允许 `confirmed`。ID 重复、引用不存在的证据、artifact 不存在，都会被拒。

工具形态等价调用（参数名与上面一一对应）：
`tgsec_case_ledger(action=hypothesis|evidence|verdict|verify|context, case="…", id="H1", claim=…, disprove_if=…, artifact=…, summary=…, role=…, effect=…, reason=…, status=…, evidence_ids=[…])`

## 五、报告模板

```
templates/finding-report.md     单条发现（observation → reproduction → impact）
templates/engagement-report.md  整体交付（发现列表 + 覆盖面 + 未测面）
```

## 六、纪律（与 tgsec-kb 同源，违反即越界）

1. 仅对用户声明授权范围动手；不扩大、不擅自打公网。
2. 证据三件套齐了才算发现；扫描器输出标"待确认"。
3. 报告与日志脱敏（Token/口令/密钥/PII → `[REDACTED]`），**原文全文不入库**。
4. 同一手法两次无效就换面，不要同参数硬撞。
5. 破坏性/不可逆操作先汇报再执行（除非用户已明确全权授权该范围）。
