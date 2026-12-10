---
name: passive-recon
description: 被动信息收集（全部数据源免 API key）：证书透明度子域枚举、同 IP 反查、历史 URL、DoH、IP 归属；内置限速客户端 scripts/passive_recon.py
whenToUse: 只拿到域名/IP、还没向目标发包时；或测绘 key 不可用（Shodan 免费档、FOFA 免费账号都没有查询 API）时；需要在不暴露自身的前提下先铺资产面
role: recon
enabled: true
---

# 被动信息收集（免 key）

## 先说清楚：哪些源真的不要钱

以下结论来自实机打表（2026-12，容器内经 WARP 出口）：

| 源 | 接口 | 拿到什么 | 需要 key | 实测 |
|---|---|---|---|---|
| 证书透明度 certspotter | `api.certspotter.com/v1/issuances` | 子域（含通配） | ❌ | 200，但共享出口常 429 |
| 证书透明度 crt.sh | `crt.sh/?q=%.<domain>&output=json` | 子域 | ❌ | 200（必须带 UA + 退避） |
| hackertarget | `api.hackertarget.com/hostsearch/` `/reversedns/` `/dnslookup/` | 子域→IP、PTR、DNS 记录 | ❌ | 200，配额很低 |
| rapiddns | `rapiddns.io/sameip/<ip>` | 同 IP 域名 | ❌ | 200（仅 sameip 可用） |
| urlscan | `urlscan.io/api/v1/search/?q=domain:<d>` | 历史扫描的 URL/IP/Server/标题 | ❌ | 200 |
| Wayback | `web.archive.org/cdx/search/cdx` | 历史 URL（含已下线接口） | ❌ | 200 |
| Google DoH | `dns.google/resolve?name=<d>&type=<t>` | A/AAAA/NS/MX/TXT | ❌ | 200 |
| ip-api | `ip-api.com/json/<ip>` | 国家/城市/ISP/ASN | ❌ | 200 |

**收费/要 key 的，别指望免费额度能测绘**（实测）：

- **Shodan**：`plan=oss` 的 key，`api-info` 显示 `query_credits=0`、`member=false`；`host/search`、`host/<ip>`、`dns/domain`、`dns/resolve`、`dns/reverse` **全部 403 `Requires membership or higher to access`**，只有 `host/count` 返回数字。免费档等于没有 API。→ 见技能 `shodan-recon` 的权限预检。
- **FOFA**：注册用户无 API（页面 300 次/月），API 要会员。→ 见技能 `fofa-recon`。
- **Hunter / Quake**：注册送少量积分，能查但很快见底，属"打一两枪"的量级。

## 客户端

`scripts/passive_recon.py`（只用标准库，单线程，逐源限速，429/5xx 指数退避，单个源失败不影响其它源）。

```bash
# 技能目录在本机的位置，容器内是 $ARTEX_HOME/skills
SK="${ARTEX_HOME:-/app}/skills/passive-recon/scripts/passive_recon.py"
python3 "$SK" subs   example.com              # 子域：certspotter + crt.sh + hackertarget
python3 "$SK" revip  203.0.113.10             # 同 IP 反查：rapiddns + PTR
python3 "$SK" pages  example.com --limit 100  # urlscan 历史扫描
python3 "$SK" wayback example.com             # 历史 URL
python3 "$SK" dns    example.com              # DoH 五类记录
python3 "$SK" ipinfo 203.0.113.10             # IP 归属
python3 "$SK" all    example.com              # subs + dns + pages + 前 5 个公网 IP 的 revip
```

输出：`runs/passive-<mode>-<slug>.jsonl`，每行一个对象：

```json
{"source":"ct","kind":"subdomain","host":"www.example.com","ip":"","port":"",
 "title":"","org":"","product":"","extra":""}
```

stderr 打每个源的条数与失败原因，stdout 打唯一主机名/唯一 IP 数与前若干条预览。

## 三个实战流程

**1. 只有域名 → 资产面**

```bash
python3 "$SK" subs target.com
python3 "$SK" dns  target.com
# 从输出里挑公网 IP，逐个反查同 IP 站点，找旁站与同源
python3 "$SK" revip <公网IP>
```

**2. 只有 IP → 反查域名 → 再按域名扩**

`revip` 出域名后对每个域名跑 `subs`，再 `urlscan` 拉历史页面找后台路径。

**3. 找已下线/被删的接口**

`wayback` 拿历史 URL，重点看 `/api/`、`/admin`、`*.bak`、`*.zip`、`/upload`；历史存在但当前 404 的路径，往往后端还在。

## 陷阱（实测踩过的）

1. **crt.sh 会 429**。必须带浏览器 UA、请求间隔 ≥3s、失败退避重试。脚本已内置；自己手搓 `curl` 大概率第一次就吃 429。
2. **certspotter 在共享出口 IP 上经常 429**（WARP 出口被很多人用过）。退避后仍 429 就跳过——crt.sh + hackertarget 是主力，别在它上面耗时间。
3. **rapiddns 只有 `sameip` 能用**，`/same/<domain>` 返回 404。别照抄老教程。
4. **CDN 的 IP 反查是噪音**。Cloudflare/CloudFront 上一个 IP 挂着上万个无关域名。反查前先确认目标是否在 CDN 后面（`dig` 出来的 IP 落在 `104.16.0.0/13`、`172.64.0.0/13` 这类段，基本就是 CF）。真 CDN 目标该走证书透明度 + 历史 DNS，不是同 IP 反查。
5. **hackertarget 免费配额很低**，超限返回 `API count exceeded`。脚本会把它当成失败源记进 notes，不会重试到被封。
6. **私网 IP 不要反查**。`all` 模式已过滤 10/8、172.16/12、192.168/16、127/8、169.254/16、100.64/10；手搓时自己看着点，内网地址喂给 rapiddns 只会返回垃圾。
7. **urlscan 的 `domain:` 会把子域一起匹配**，量大时先 `--limit 20` 看样本再放量。

## 纪律

- **只收集授权清单内主体的信息**；清单外主体不碰。
- 只走公开/被动数据源，**不向目标主机发包**（主动探测是 `active-scan` / `recon-pipeline` 的活）。
- 单线程、逐源限速，不并发、不换 IP 绕过 429——被限速就换下一个源。

## 落库

每条发现调 `redteam_asset_add`，`provenance="passive"`，`tool` 写具体源（`crt.sh` / `certspotter` / `rapiddns` / `urlscan` / `hackertarget` / `wayback` / `doh` / `ip-api`）；
`kind=subdomain` 的写 `names`，`kind=ptr` 的出域名，`kind=page` 的带 `url` 与 `title`，`kind=ipinfo` 的补 `org`/`asn`。

同源扩线完整流程（指纹提取 → 反查 → CDN 穿透 → 旁站）见技能 `infra-pivot`。
