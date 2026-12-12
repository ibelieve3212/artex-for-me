#!/usr/bin/env bash
# ARTEX 部署自检 —— 只读，不改任何东西，随时可跑。
#
#   ./doctor.sh            一次性输出全部结论
#   ./doctor.sh --wait     若后端未就绪，最多等 240s 再判
#
# 判据来自实际踩过的坑，不是想当然：
#   · 健康 = /api/health 返回 200 或日志出现 backend listening on。
#     进程在跑但后端没监听时 /api/health 是空响应，不能只看容器 Up。
#   · 出口必须 warp=on/plus。warp-svc daemon 会自己 panic，
#     而容器 PID 1 还活着 → docker ps 仍显示 Up (unhealthy)，
#     流量却已经裸奔在宿主 IP 上。要打 trace 看 ip= 才作数。
#   · 两侧 revision 要一致：镜像 label 的 git sha 与 /api/health 自报的 version。
#   · 磁盘、Docker 占用、KB/CVE 装载量、回收是否在干活，这四个是日常主要故障面。
set -uo pipefail

DIR=$(cd "$(dirname "$0")" && pwd)
ENV_FILE=$DIR/.env
APP=artex-for-me
WARP=artex-fm-wg
PG=artex-fm-pg
REPO=ghcr.io/ibelieve3212/artex-for-me
HEALTH=http://127.0.0.1:9787/api/health
WAIT=0
[ "${1:-}" = "--wait" ] && WAIT=1

t() { local s="$1"; shift; timeout "$s" "$@"; }
sec() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
ok()   { printf '  \033[32m✓\033[0m %s\n' "$*"; }
bad()  { printf '  \033[31m✗\033[0m %s\n' "$*"; }
warn() { printf '  \033[33m!\033[0m %s\n' "$*"; }
kv()   { printf '  %-18s %s\n' "$1" "$2"; }

PROBLEMS=0
problem() { PROBLEMS=$((PROBLEMS+1)); bad "$*"; }

sec "容器"
t 20 docker ps -a --format '{{.Names}}|{{.State}}|{{.Status}}|{{.Image}}' \
  | awk -F'|' '$1=="'"$APP"'"||$1=="'"$WARP"'"||$1=="'"$PG"'" {
      printf "  %-14s %-10s %-28s %s\n", $1, $2, $3, $4 }'
APP_STATE=$(t 10 docker inspect "$APP" --format '{{.State.Status}}' 2>/dev/null)
APP_EXIT=$(t 10 docker inspect "$APP" --format '{{.State.ExitCode}}' 2>/dev/null)
APP_RESTARTS=$(t 10 docker inspect "$APP" --format '{{.RestartCount}}' 2>/dev/null)
APP_FAILING=$(t 10 docker inspect "$APP" --format '{{if .State.Health}}{{.State.Health.FailingStreak}}{{else}}-{{end}}' 2>/dev/null)
[ "$APP_STATE" = running ] || problem "$APP 状态=$APP_STATE exit=$APP_EXIT"
[ "${APP_RESTARTS:-0}" = 0 ] || warn "$APP 重启过 $APP_RESTARTS 次"

sec "后端就绪"
probe_ready() {
  t 10 curl -fsS -m 8 "$HEALTH" 2>/dev/null && return 0
  t 10 docker logs "$APP" 2>&1 | grep -q "backend listening on" && return 0
  return 1
}
if probe_ready >/dev/null; then
  ok "/api/health 可达，后端已监听"
else
  if [ "$WAIT" = 1 ]; then
    warn "后端未就绪，最多等 240s ..."
    ready=0
    for i in $(seq 1 48); do
      sleep 5
      probe_ready >/dev/null && { ok "$((i*5))s 后就绪"; ready=1; break; }
    done
    [ "$ready" = 1 ] || problem "240s 内后端仍未监听（健康检查连续失败 ${APP_FAILING:-?} 次）"
  else
    problem "后端未监听：health 空响应且日志无 backend listening on（失败 ${APP_FAILING:-?} 次）；加 --wait 可等待"
  fi
fi

sec "版本一致性"
RUN_ID=$(t 10 docker inspect "$APP" --format '{{.Image}}' 2>/dev/null)
RUN_REV=$(t 10 docker image inspect "$RUN_ID" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' 2>/dev/null)
LAT_ID=$(t 10 docker image inspect "$REPO:latest" --format '{{.Id}}' 2>/dev/null)
LAT_REV=$(t 10 docker image inspect "$REPO:latest" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' 2>/dev/null)
SELF=$(t 12 curl -s -m 10 "$HEALTH" 2>/dev/null | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
kv "镜像 revision" "${RUN_REV:-?}"
kv "latest revision" "${LAT_REV:-?}"
kv "自报 version" "${SELF:-（取不到）}"
[ -n "$RUN_REV" ] && [ "$RUN_REV" = "$LAT_REV" ] && ok "运行的就是 latest 构建" || warn "运行镜像与本地 latest 不同"
if [ -n "$SELF" ] && [ -n "$RUN_REV" ]; then
  [ "$SELF" = "$RUN_REV" ] && ok "自报版本 = 镜像 revision" || problem "自报 $SELF ≠ 镜像 $RUN_REV"
fi
kv "IMAGE_TAG" "$(grep -E '^IMAGE_TAG=' "$ENV_FILE" 2>/dev/null | cut -d= -f2)"

sec "启动关键行"
t 20 docker logs "$APP" 2>&1 | grep -E "\[kb\]|\[cve\]|\[guard\]|backend listening" | tail -4 | sed 's/^/  /'

sec "WARP 出口"
WARP_H=$(t 10 docker inspect "$WARP" --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}no-healthcheck{{end}}' 2>/dev/null)
kv "warp 容器健康" "$WARP_H"
TRACE=$(t 35 docker exec "$APP" curl -s --max-time 25 https://cloudflare.com/cdn-cgi/trace 2>/dev/null)
kv "出口" "$(printf '%s' "$TRACE" | grep -E '^(ip|loc|warp)=' | tr '\n' ' ')"
HOST_IP=$(t 20 curl -s --max-time 12 https://api.ipify.org 2>/dev/null)
kv "宿主公网 IP" "${HOST_IP:-?}"
case "$TRACE" in
  *warp=on*|*warp=plus*) ok "流量走 WARP 隧道" ;;
  *) problem "出口不在 WARP 上（=宿主 IP 直连），warp-svc 可能已 panic；运行 warp-watchdog.sh" ;;
esac
[ "$WARP_H" = healthy ] || warn "warp 健康检查=$WARP_H"

sec "知识库 / 语料"
t 20 docker logs "$APP" 2>&1 | grep -E "^\[kb\]|\[kb\] 知识库已加载" | tail -1 | sed 's/^/  /'
t 20 docker logs "$APP" 2>&1 | grep "\[cve\]" | tail -1 | cut -c1-96 | sed 's/^/  /'

sec "回收是否在干活"
N=$(t 20 docker logs "$APP" 2>&1 | grep -c "workspace-retention")
kv "workspace-retention" "$N 次"
if [ "$N" -eq 0 ]; then
  warn "启动后还没轮到（按周期跑，不是启动即跑）；刚部署完属正常"
else
  t 20 docker logs "$APP" 2>&1 | grep "workspace-retention" | tail -1 | sed 's/^/  /'
fi

sec "磁盘 / Docker"
t 20 df -h / 2>/dev/null | tail -1 | sed 's/^/  /'
USED_PCT=$(t 20 df --output=pcent / 2>/dev/null | tail -1 | tr -dc '0-9')
[ -n "$USED_PCT" ] && [ "$USED_PCT" -ge 90 ] && problem "根分区已用 ${USED_PCT}%"
t 30 docker system df 2>/dev/null | sed 's/^/  /'
TASKS_DIR=$DIR/state/data/tasks
if [ -d "$TASKS_DIR" ]; then
  SZ=$(t 90 du -sh "$TASKS_DIR" 2>/dev/null | cut -f1)
  kv "tasks 占用" "${SZ:-（du 超时，目录很大）}"
  kv "任务目录数" "$(t 20 ls -1 "$TASKS_DIR" 2>/dev/null | wc -l)"
fi

sec "看门狗"
if [ -f /etc/systemd/system/artex-warp-watchdog.timer ]; then
  kv "timer" "$(t 10 systemctl is-enabled artex-warp-watchdog.timer 2>&1)/$(t 10 systemctl is-active artex-warp-watchdog.timer 2>&1)"
  t 5 tail -2 /var/log/artex-warp-watchdog.log 2>/dev/null | sed 's/^/  /'
else
  warn "未安装（warp daemon 崩溃时无人兜底）"
fi

sec "结论"
if [ "$PROBLEMS" -eq 0 ]; then
  printf '  \033[32m全部通过\033[0m\n'
  exit 0
fi
printf '  \033[31m%d 项异常\033[0m\n' "$PROBLEMS"
exit 1
