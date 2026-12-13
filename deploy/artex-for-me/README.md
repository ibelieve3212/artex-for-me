# artex-for-me · WARP 部署

一套完整的容器拓扑：`warp`（Cloudflare WARP 出口）+ `postgres` + `app`（artex 本体）。
**app 没有自己的网络命名空间**，它和 `warp` 共享 netns，所有出站流量经 WARP。

> 仓库根目录还有一份 `docker-compose.yml`（43 行），那是**不带 WARP 的极简版**，只跑
> `postgres + artex`、直接暴露 8787。两套不要混用。本目录这份是生产在用的那套。

---

## 1. 先决条件

| 项 | 要求 |
|---|---|
| Docker | 20.10+（要用 `network_mode: service:` 与 `device_cgroup_rules`） |
| Docker Compose | v2（命令是 `docker compose`，不是 `docker-compose`） |
| 内核模块 | `tun`（WARP 需要）。没有就 `modprobe tun` |
| 磁盘 | ≥ 10 GB（镜像 ~1 GB + PG 数据 + 武器库语料） |
| 内存 | ≥ 3 GB（app 限 2g、PG 限 1g） |

`device_cgroup_rules: 'c 10:200 rwm'` 对应 `/dev/net/tun`。宿主机没有这个设备时 warp 起不来：

```bash
ls -l /dev/net/tun || (sudo modprobe tun && ls -l /dev/net/tun)
```

---

## 2. 准备目录

`./state` 是**全部持久数据**，容器重建不丢；`./data/warp` 是 WARP 的注册身份，删了会重新注册（出口 IP 会变）。

```bash
mkdir -p artex-for-me && cd artex-for-me
# 把本目录的 docker-compose.yml、.env.example 拷进来
cp /path/to/deploy/artex-for-me/docker-compose.yml .
cp /path/to/deploy/artex-for-me/.env.example .env

# 目录骨架（缺任何一个，对应的卷挂载会失败或悄悄降级）
mkdir -p state/data state/redteam state/skills state/home state/cache data/warp

# 语料（knowledge.db / cve.db / pocs/）不进镜像，必须自己放进来。
# 没有的话 kb_* 与 cve_search 工具不会注册，启动日志会写「[kb] 未配置知识库」。
ls state/redteam/knowledge.db state/redteam/cve.db

# jwt.key：密钥落点必须在卷内，否则每次重建都换密钥，已存的会话/凭据 secret 全部解不开。
# 文件不存在时程序会自建；提前生成也可以：
[ -f state/jwt.key ] || head -c 32 /dev/urandom > state/jwt.key
```

**必须改 `.env` 的四个值**（其余有默认）：

```bash
IMAGE_TAG=sha-xxxxxxx          # 必填，无默认
POSTGRES_PASSWORD=...          # 必填，无默认
CALLBACK_ADDR=<公网IP>:9787     # 必填，无默认；目标要能访问到
WEB_PORT=9787                  # 与 CALLBACK_ADDR 的端口保持一致
```

查最新镜像标签：

```bash
# 需要先 docker login ghcr.io（镜像仓库是私有的）
TOKEN=$(curl -s "https://ghcr.io/token?scope=repository:ibelieve3212/artex-for-me:pull&service=ghcr.io" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])')
curl -s -H "Authorization: Bearer $TOKEN" \
  "https://ghcr.io/v2/ibelieve3212/artex-for-me/tags/list" \
  | python3 -c 'import sys,json;print("\n".join(sorted(json.load(sys.stdin)["tags"])))' | tail -5
```

---

## 3. 启动（一条命令）

```bash
docker compose up -d
```

三个服务的先后由 compose 自己排：`postgres` 有 healthcheck，`app` 的 `depends_on` 带
`condition: service_healthy`；`warp` 先于 `app` 启动，app 的端口发布在 warp 的 netns 上。

实测（Docker 27.4.1 / Compose v2.32.1，`docker compose down` 后冷启动）：

```
Container artex-fm-pg  Started
Container artex-fm-wg  Started
Container artex-fm-pg  Waiting
Container artex-fm-pg  Healthy          ← PG 健康后才拉 app
Container artex-for-me Started

artex-fm-pg    Up 57 seconds (healthy)
artex-fm-wg    Up 57 seconds (healthy)
artex-for-me   Up 51 seconds (healthy)
```

从零到三个容器 healthy 约 60 秒，app 真正监听约 40 秒（建连接池 → 删废弃索引 →
起共享 Chrome → 起 8788 录制代理）。启动期健康检查会一直失败，这是正常的。

> 旧版 docker 上曾经出现过 app 卡 `Created`、旧容器卡 `Removal In Progress` 的
> netns 竞争。如果碰到，分两步起：`docker compose up -d postgres warp`，
> 等 PG healthy 后再 `docker compose up -d app`。

---

## 4. 验证

app 从 start 到真正监听约 **40 秒**（建连接池 → 删废弃索引 → 起共享 Chrome → 起 8788 录制代理）。
启动期健康检查会一直失败，这是正常的。

```bash
# 判据一：健康接口（这是权威，version 应等于 IMAGE_TAG 里的提交号）
curl -fsS http://127.0.0.1:${WEB_PORT:-9787}/api/health
# {"ok":true,"service":"artex","version":"<完整commit>"}

# 判据二：启动日志出现 listening
docker compose logs app | grep "backend listening on"

# 判据三：三件套都在跑
docker compose ps
```

浏览器打开 `http://<宿主IP>:<WEB_PORT>`，默认账号 `ARTEX`，首次登录按提示设口令。

---

## 5. 硬约束与坑（改任何一行前先读）

### 端口只能发布在 warp 上

`app` 是 `network_mode: "service:warp"`，**没有自己的 netns**，所以：

- 端口映射写在 `warp` 服务里（`"${WEB_PORT}:8787"`）
- `docker port artex-for-me` 永远是空 —— 这是正常的，不是故障
- `app` 的所有流量走 `127.0.0.1` 时，命中的是 **warp 的** loopback

### 容器名解析不了，只能用固定 IP

WARP 会覆盖 netns 的 `resolv.conf`，`postgres` 这种服务名解析不出来；而 docker 又禁止在共享
netns 上加 `--dns` / `extra_hosts`（报 conflicting options）。所以：

- `warpnet` 用固定网段 `172.31.88.0/24`
- PG 固定 `172.31.88.5`、warp 固定 `172.31.88.2`
- DSN 里直接写 IP，**不要**改成 `postgres:5432`

改网段时三个值（`WARP_SUBNET` / `PG_IP` / `WARP_IP`）必须同步改。

### warp 的健康状态依赖 app

warp 容器自己的健康检查会走共享 netns 的 loopback 探 8787 —— 也就是由 app 提供的服务。
**app 一停，warp 就会短暂变成 unhealthy**，这不是 warp 坏了。app 起来后下个检查周期会自己恢复。

### 连接预算不能超过 PG 的 max_connections

`ARTEX_PG_MAX_CONNS_API + ARTEX_PG_MAX_CONNS_WORKER` 必须 ≤ `max_connections - 10`
（10 条留给运维 psql、健康检查、并存实例）。超了**进程直接拒绝启动**，容器会反复重启。

```bash
docker compose exec postgres psql -U artex -d artex -tAc "SHOW max_connections"   # 默认 100
```

池是**启动时建的**，改完这两个值必须 `docker compose up -d --no-deps app` 重建。

### 运行期开关不要写进 .env

这 5 项是**界面可调**的（系统 → 设置 → 运行期策略）：

```
ARTEX_CMD_CONCURRENCY / ARTEX_CMD_QUEUE_LIMIT / ARTEX_BRUTE_FORCE_BLOCK
ARTEX_ENDLESS_RUN / ARTEX_ENDLESS_ALLOW
```

优先级是 `环境变量 > 界面存库 > config.json > 内置默认`。只要键出现在容器环境里，界面上
对应开关就会被打上「环境变量锁定」并**禁用**（哪怕值是 0）。compose 里已把它们注释掉，
保持注释状态即可。

### 内存与 /dev/shm

PG 的 `shm_size: 512m` 不能省：并行查询要按 `shared_buffers` 比例扩 `/dev/shm`，
默认 64 MB 会报 `could not resize shared memory segment ... No space left on device`。

`app` 的 `mem_limit: 2g` 是实测下限：共享 Chrome + worker 并发跑满时低于这个值会被 OOM kill。

---

## 6. 升级到新镜像

`.env` 里 `IMAGE_TAG=latest`，CI 每次推 main 都会把 `latest` 指到新构建，所以升级不需要改 `.env`：

```bash
cd artex-for-me
docker compose pull app                        # 拉新镜像，旧镜像变 <none>
docker compose up -d --no-deps app             # 只重建 app，不动 PG 与 warp
docker image prune -f                          # 收掉旧的悬空镜像
```

重建后等 40 秒左右，再按第 4 节验证 `version` 是否等于新提交的 sha（`/api/health` 自报的
version 就是镜像 label 里的 revision）。

失败回滚：把 `IMAGE_TAG` 改成上一版 `sha-xxxxxxx` 再 `docker compose up -d --no-deps app`。

### 两个会踩的坑

**1. `--no-deps` 不能省。** 不加它，compose 会连带重启 postgres 与 warp；warp 重启会换 netns，
app 必须跟着重建，整个栈会断一次。

**2. 绝对不要用 `docker compose restart`。** 实测过一次：`docker compose restart` 把三个容器
一起重启，warp 拿到了新 netns，app 还挂在旧的上 ——

```
docker exec artex-for-me curl 127.0.0.1:8787/api/health   →  200   （容器内通）
宿主    curl 127.0.0.1:9787/api/health                →  000   （exit=56）
docker exec artex-fm-wg ss -ltn | grep 8787          →  无      （netns 里没监听）
```

宿主 `docker-proxy` 明明在 `9787` 上 LISTEN，转过去目标 netns 里没人应答，TCP 就被 reset，
浏览器打开是空白，看起来像「数据没读到」，其实数据库和 KB 都好好的。

必须重启全部时，用 `down` + `up`（会按依赖顺序重建）：

```bash
docker compose down && docker compose up -d
```

或者分两步：

```bash
docker compose up -d --force-recreate postgres warp   # 等 PG healthy
docker compose up -d --no-deps --force-recreate app   # 再起 app
```

判据：warp 容器里 `ss -ltn` 能看到 `*:8787` 和 `*:8788`，才算 netns 对接成功。

---

## 7. 排障对照表

| 现象 | 原因 | 处理 |
|---|---|---|
| `docker port artex-for-me` 为空 | app 共享 warp 的 netns | 正常。查 `docker port artex-fm-wg` |
| WebUI 打不开、`health` 超时 | app 还没 listen（启动约 40s） | 等；`docker compose logs app \| grep listening` |
| app 卡 `Created`、旧容器卡 `Removal In Progress` | 上次 `up` 被中断 | `docker compose up -d --no-deps app` 重跑一次；仍卡则 `docker rm -f artex-for-me` 后重试 |
| 容器反复重启、日志报连接预算超限 | 预算 > `max_connections - 10` | 下调 `ARTEX_PG_MAX_CONNS_*` |
| `warp` 变 unhealthy | 它的健康探针依赖 app | app 起来后自动恢复；持续不恢复查 `docker compose logs warp` |
| 启动日志「[kb] 未配置知识库」 | `state/redteam` 里没有 `knowledge.db` | 放入语料，重建 app |
| 工具报 unknown tool / 隧道静默降级 | `ARTEX_*_PATH` 指向了空卷 | 确认镜像内 `/app/tools` 有文件；compose 里这几个变量别删 |
| 会话/凭据全部解不开 | `ARTEX_KEY_DIR` 指到了镜像层 | 必须指 `/app/data/keys`（卷内） |
| 目标回连不上 | `CALLBACK_ADDR` 写了 localhost | 改成目标可达的公网 IP，端口等于 `WEB_PORT` |

---

## 8. 一个会慢慢杀死宿主机的坑：`propagation: rshared`

compose 里 `./state` 的 bind 挂载必须用 `rslave`，**不能用 `rshared`**。

`rshared` 是双向传播：容器启停时挂载事件会漏回宿主，宿主同一路径就多一层，再漏回容器，逐次累积。
实测跑一天后宿主 `/proc/mounts` 里同一个 `state/redteam` 攒了 **1446 条**，然后：

- `mount(8)` / `df(1)` 要遍历整张挂载表，单次执行几十秒
- 内核 `sys%` 打到 84%，`load average` 44（4 核机器）
- `logrotate` 撞上卡死的 IO 进 D 状态出不来，`pkill -f logrotate` 杀不掉（cmdline 读不出，`ps` 显示成 `(ogrotate)`，得按 PID `kill -9`）
- WebUI 整个卡死，`/api/health` 无响应

### 怎么发现

```bash
wc -l < /proc/mounts                                   # 正常几十条，出问题上千
awk '{print $2}' /proc/mounts | sort | uniq -c | sort -rn | head   # 看哪个路径重复
```

必须读 `/proc/mounts`（VFS 直接导出，秒回），**不要**用 `mount` 命令（它要遍历索引，卡住时几十秒不返回）。

### 怎么修 —— 别循环 umount

对一个已被重复挂载上千次的路径循环 `umount -l` 会把机器彻底搞死：每剥离一层都要重建整张挂载表的
rbtree，`-l`（lazy）把销毁推迟到引用归零，销毁队列会堆到几千个 `struct mount`，在 4 核上会锁死内核，
连 sshd 都发不出 banner。

正确做法二选一：

1. **重启**（最省事，零风险）。脏条目只在宿主命名空间里，不影响新起的容器。
2. 整体重挂：`docker compose down` → `mount --make-private /` → `mount -o remount /` → 再 `up`。

根治只能改 compose：把 `rshared` 全换成 `rslave`（单向，宿主→容器）。
这个仓库的模板已经是 `rslave`。

### 附带：别让 rclone 之类的挂载服务跟着乱来

如果宿主上还有 `rclone mount gdrive:` 这类服务，注意它是 systemd 管的：

```bash
systemctl status rclone-gdrive.service      # 看是不是 Restart=always
systemctl stop rclone-gdrive.service
systemctl disable rclone-gdrive.service     # 只 stop 不够，下次重启会回来
```

**`pkill -9` 杀不掉它** —— 服务会自动重启，进程 PID 一直变。必须先停服务再杀进程。
