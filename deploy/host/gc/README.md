# 宿主机磁盘回收（GC）脚本 —— **仅用于旧版部署**

> **当前版本的 artex 已经内置了等价能力**，不需要这套宿主脚本。
> 见 `server/workspace_retention.go`：开机启动、每 10 分钟一次，清的东西与这里
> 完全一致（git pack / `*.git` / node_modules / 镜像层 / playwright-browsers /
> 压缩包 / pip、npm 缓存），并且多两个这里做不到的性质：
>
> - **只动终态意图**（`done/blocked/exhausted/stopped`）的工作区。本脚本只看
>   「目录空闲 N 分钟」，一个正在跑的长任务工作区 3 分钟没写入就会被它当垃圾删掉。
> - 不依赖 systemd、不需要 flock、不起 `df` 子进程（用 `Statfs` 系统调用）。
>
> 所以：**部署升级到含 `workspace_retention.go` 的版本后，请删掉这两个 timer
> 和 `/usr/local/bin` 下的脚本**：
>
> ```bash
> systemctl disable --now artex-gc.timer artex-gc-emergency.timer
> rm -f /etc/systemd/system/artex-gc.{service,timer} \
>       /etc/systemd/system/artex-gc-emergency.{service,timer}
> rm -f /usr/local/bin/gc-redownloadable.sh /usr/local/bin/emergency-gc.sh
> rm -rf /usr/local/share/artex-gc
> systemctl daemon-reload
> ```
>
> 只有当**仍有一套跑旧版本二进制的部署**（例如 `/root/artex-warp`）需要清盘时，
> 才继续用这套脚本。两套同时清同一个目录会互相干扰——它们各自看到的"空闲"
> 判断不一致。

---

这两个脚本不在应用镜像里，跑在宿主上，由 `artex-gc.timer` / `artex-gc-emergency.timer`
拉起，清理 `/root/artex-warp/state/data/tasks` 下"一条命令就能重新拿回来"的内容。
**路径是写死的**，换成别的部署必须改 `T=`。

本目录是**加固后的规范化版本**。装机前先和宿主机上的现有副本 diff 一遍：

```bash
diff /usr/local/bin/gc-redownloadable.sh ./gc-redownloadable.sh
diff /usr/local/bin/emergency-gc.sh     ./emergency-gc.sh
```

## 为什么改

2026-12 的一次事故：两个 timer 分别每 5 分钟 / 每 1 分钟拉起脚本，脚本之间**没有互斥**，
单轮 GC 又要跑好几分钟，于是实例不断叠加。每条实例都在跑 `find` / `du`，再叠上 worker
同时发起的全盘 `find /`，4 核 3.9G 的机器 IO 被打满，systemd、dockerd、WebUI 一起僵死，
容器进入 `Removal In Progress` 拔不出来。

三处修复：

| 修复 | 位置 | 作用 |
|---|---|---|
| `flock -n /run/artex-gc.lock` | `gc-redownloadable.sh` 顶部 | 单轮没跑完时，下一次直接退出，不再叠加 |
| `timeout 5 df` | `avail_mb()` / 紧急脚本 | `df` 卡住时放弃本轮，不用假数字做删除判断 |
| 日志按 5MB 截断 | `cap_log()` | 事故里日志涨到几百 MB，`logrotate` 自己也卡在 D 状态，指望不上 |

紧急脚本本身**不拿锁**：它只判断空间、然后 `exec` 主脚本，锁统一在主脚本里拿。
两处都拿锁会自锁（`exec` 后是同一个进程）。

## 同样建议加上 systemd 侧的兜底

GC 是后台回收，永远不该和业务抢 CPU / IO。在 `.service` 里补：

```ini
[Service]
Nice=19
IOSchedulingClass=idle
TimeoutStartSec=15min
TimeoutStopSec=30s
```

`TimeoutStartSec` 是最后一道防线：即使哪天又出现某个 `find` 卡在 D 状态，systemd 也会
把这一轮收掉，而不是让它挂到下一次重启。

紧急 timer 只保留"开机补一次 + 低于阈值时触发"的语义即可；每分钟空转本身不贵
（现在只有一次 `df`），但如果你不需要 1 分钟粒度，改成 `OnUnitActiveSec=10min` 更省。

## 安装

```bash
sudo ./install.sh
```

`install.sh` 幂等，会做这些事：语法检查 → 按脚本里的 `T=` 校验目标目录是否存在 →
装脚本到 `/usr/local/bin` → 装四个 unit 到 `/etc/systemd/system` → `daemon-reload` →
`enable --now` 两个 timer → 打印 `systemctl list-timers`。升级就再跑一次。

想手工装也行：

```bash
install -m 0755 gc-redownloadable.sh /usr/local/bin/gc-redownloadable.sh
install -m 0755 emergency-gc.sh     /usr/local/bin/emergency-gc.sh
install -m 0644 artex-gc.service artex-gc.timer \
                artex-gc-emergency.service artex-gc-emergency.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now artex-gc.timer artex-gc-emergency.timer
```

验证互斥是否生效（手工同时起两个，第二个应立刻打印"跳过"）：

```bash
/usr/local/bin/gc-redownloadable.sh 1 1 &
/usr/local/bin/gc-redownloadable.sh 1 1   # 立刻返回，日志里出现「跳过：上一轮 GC 仍在运行」
tail -5 /var/log/artex-gc.log
```

## 注意

这两个脚本清的是 `artex-warp` 那套部署的数据目录。`artex-for-me` 的 `state/data` 是另一
份，删之前先确认 `T=` 指向哪个目录 —— 写错就是删掉别的部署的任务产出。
