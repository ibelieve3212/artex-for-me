#!/usr/bin/env bash
# WARP 隧道看门狗 —— 宿主机上由 systemd timer 每 3 分钟调用一次。
#
# 为什么需要它（不是重复功能，是唯一的兜底）：
#   warp-svc 这个 daemon 会自己 panic：
#
#     panicked at warp/src/warp_service.rs:354:21:
#     Critical task unexpectedly stopped:
#       connection task panic: Tunnel in/out loop
#         task N panicked: "to reserve space on send task: PollSendError(None)"
#     Dropping WarpService
#
#   panic 之后容器里的 PID 1（/entrypoint.sh，pid 1）还活着、gost 还在跑，
#   所以容器既不退出也不算 unhealthy 重启 —— docker 的 restart 策略完全救不了。
#   表现是 docker ps 显示 Up N hours (unhealthy)，但出口已经变成宿主 IP，
#   整个 app 的流量在裸奔直连。实测 17 小时没人发现。
#
# 判据两条，任一成立就重建：
#   1) 容器里 warp-cli 连不上 daemon（daemon 崩了）
#   2) 出口 trace 里不是 warp=on / warp=plus（隧道没建起来）
#
# 必须连带重建 app：app 是 network_mode: service:warp，
# warp 重建后 netns 换了，app 原来的网络句柄全部失效，只重建 warp 会让 app 变僵尸。
#
# 安装（见 README 第 9 节）：
#   install -m 755 warp-watchdog.sh /usr/local/bin/artex-warp-watchdog.sh
#   cp artex-warp-watchdog.{service,timer} /etc/systemd/system/
#   systemctl daemon-reload && systemctl enable --now artex-warp-watchdog.timer
set -uo pipefail

DIR=${ARTEX_DEPLOY_DIR:-/root/artex-for-me}
LOCK=/run/artex-warp-watchdog.lock
LOG=/var/log/artex-warp-watchdog.log
COMPOSE="docker compose -f $DIR/docker-compose.yml --env-file $DIR/.env"

# 单实例锁：上一轮还没跑完就跳过，绝不叠实例
# （历史上 GC 脚本就是因为没有 flock，在 df 卡住时叠了几十个实例把机器拖死）
exec 9>"$LOCK" || exit 0
flock -n 9 || exit 0

log() { echo "$(date '+%F %T') $*" >> "$LOG"; }

# 日志自截断，超 2MB 留最后 500 行
if [ -f "$LOG" ] && [ "$(stat -c %s "$LOG" 2>/dev/null || echo 0)" -gt 2097152 ]; then
  tail -500 "$LOG" > "$LOG.tmp" 2>/dev/null && mv "$LOG.tmp" "$LOG"
fi

recreate() {
  log "$1 → 重建 warp + app"
  cd "$DIR" || exit 0
  timeout 90 $COMPOSE stop app >/dev/null 2>&1 || true
  timeout 180 $COMPOSE up -d --force-recreate warp >/dev/null 2>&1 || { log "warp 重建失败"; exit 1; }
  sleep 25
  timeout 180 $COMPOSE up -d --no-deps app >/dev/null 2>&1 || log "app 重建失败"
  log "重建完成"
  exit 0
}

# 判据一：daemon 活着吗
if ! timeout 15 docker exec artex-fm-wg warp-cli --accept-tos status 2>&1 | grep -q "Connected"; then
  recreate "daemon 不可用"
fi

# 判据二：出口真的走隧道吗（daemon 活着也可能隧道没建）
out=$(timeout 30 docker exec artex-for-me curl -s --max-time 25 https://cloudflare.com/cdn-cgi/trace 2>/dev/null)
case "$out" in
  *warp=on*|*warp=plus*) log "ok $(printf '%s' "$out" | grep -E '^ip=' | head -1)"; exit 0 ;;
esac
recreate "隧道未生效 $(printf '%s' "$out" | grep -E '^(ip|warp)=' | tr '\n' ' ')"
