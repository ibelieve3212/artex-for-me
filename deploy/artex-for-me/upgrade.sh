#!/usr/bin/env bash
# ARTEX 升级 / 回滚脚本 —— 在部署机（VM 宿主）上直接运行。
#
#   ./upgrade.sh             拉最新镜像并重建 app；镜像没变就什么都不做
#   ./upgrade.sh --force     强制重建（镜像没变也重建）
#   ./upgrade.sh --check     只看状态，不做任何改动
#   ./upgrade.sh --rollback  回滚到上一次升级前的镜像
#
# 设计前提（都是踩过的坑，改之前先看 README 第 8、9 节）：
#   1. .env 里 IMAGE_TAG=latest。不再用 sha-<commit> 手工对标签 ——
#      那样本地 latest 会停在几小时前的缓存，而远端早就换了。
#   2. app 是 network_mode: service:warp，只重建 app 时 warp 的 netns 必须还在。
#      所以这里绝不碰 warp；warp 挂了走 warp-watchdog.sh 或系统 timer。
#   3. 健康判据是「/api/health 返回 200 或日志出现 backend listening on」，
#      最长 240s。实测冷启动 41~65s，不设这么长会误判成失败然后白回滚。
#   4. 升级前把旧镜像 ID 记下来并打 :rollback 标签，失败时能一键回退。
#
# 退出码：0 成功 / 1 失败已回滚 / 2 前置检查不过 / 3 拉取失败（未动现网）
set -uo pipefail

DIR=$(cd "$(dirname "$0")" && pwd)
ENV_FILE="$DIR/.env"
COMPOSE_FILE="$DIR/docker-compose.yml"
REPO=ghcr.io/ibelieve3212/artex-for-me
HEALTH_URL=http://127.0.0.1:9787/api/health
CONTAINER=artex-for-me
WARP_CONTAINER=artex-fm-wg
ROLLBACK_TAG=$REPO:rollback

FORCE=0
MODE=upgrade
for a in "$@"; do
  case "$a" in
    --force)    FORCE=1 ;;
    --check)    MODE=check ;;
    --rollback) MODE=rollback ;;
    -h|--help)  sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "未知参数: $a（--help 看用法）" >&2; exit 2 ;;
  esac
done

t() { local s="$1"; shift; timeout "$s" "$@"; }
say() { printf '%s\n' "$*"; }
step() { printf '\n=== %s ===\n' "$*"; }

# 取镜像的 git revision（CI 打进 label 的），取不到返回空
rev_of() { t 10 docker image inspect "$1" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' 2>/dev/null; }
id_of()  { t 10 docker image inspect "$1" --format '{{.Id}}' 2>/dev/null; }

# 等 app 就绪。返回 0 就绪 / 1 超时
wait_health() {
  local i st
  for i in $(seq 1 48); do
    sleep 5
    if t 8 docker exec "$CONTAINER" curl -fsS "$HEALTH_URL" >/dev/null 2>&1; then
      say "  就绪：${i}0s 内 /api/health 返回 200" | sed "s/${i}0s/$((i*5))s/"
      return 0
    fi
    t 8 docker logs "$CONTAINER" 2>&1 | grep -q "backend listening on" && {
      say "  就绪：$((i*5))s 内日志出现 backend listening on"; return 0; }
    if [ $((i % 6)) -eq 0 ]; then
      st=$(t 10 docker inspect -f '{{.State.Status}}' "$CONTAINER" 2>/dev/null)
      say "  [$((i*5))s] 容器状态=$st"
    fi
  done
  return 1
}

show_status() {
  local running_img running_id running_rev latest_id latest_rev ver
  running_img=$(t 10 docker inspect "$CONTAINER" --format '{{.Config.Image}}' 2>/dev/null)
  running_id=$(t 10 docker inspect "$CONTAINER" --format '{{.Image}}' 2>/dev/null)
  running_rev=$(rev_of "$running_id")
  latest_id=$(id_of "$REPO:latest")
  latest_rev=$(rev_of "$REPO:latest")
  ver=$(t 15 curl -s -m 10 "$HEALTH_URL" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')

  say "  容器           $CONTAINER"
  say "  运行镜像       ${running_img:-?}"
  say "  运行镜像 ID    ${running_id:0:19}"
  say "  运行 revision  ${running_rev:-?}"
  say "  自报版本       ${ver:-?}"
  say "  本地 latest ID ${latest_id:0:19}"
  say "  latest revision ${latest_rev:-?}"
  if [ -n "$running_rev" ] && [ "$running_rev" = "$latest_rev" ]; then
    say "  → 运行的是最新构建"
  else
    say "  → 落后于本地 latest（可 ./upgrade.sh）"
  fi
  say "  .env IMAGE_TAG $(grep -E '^IMAGE_TAG=' "$ENV_FILE" 2>/dev/null | cut -d= -f2)"
  say "  warp   $(t 10 docker inspect "$WARP_CONTAINER" --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}no-healthcheck{{end}}' 2>/dev/null)"
  local out
  out=$(t 30 docker exec "$CONTAINER" curl -s --max-time 25 https://cloudflare.com/cdn-cgi/trace 2>/dev/null)
  say "  出口   $(printf '%s' "$out" | grep -E '^(ip|loc|warp)=' | tr '\n' ' ')"
  case "$out" in
    *warp=on*|*warp=plus*) : ;;
    *) say "  ⚠️  出口不在 WARP 上！warp daemon 可能又崩了（见 README 第 9 节）" ;;
  esac
}

step "前置检查"
[ -f "$ENV_FILE" ]     || { say "  ✗ 缺 $ENV_FILE（从 .env.example 复制）"; exit 2; }
[ -f "$COMPOSE_FILE" ] || { say "  ✗ 缺 $COMPOSE_FILE"; exit 2; }
t 10 docker info >/dev/null 2>&1 || { say "  ✗ docker 不可用"; exit 2; }
COMPOSE="docker compose -f $COMPOSE_FILE --env-file $ENV_FILE"
if ! t 60 $COMPOSE config -q 2>&1; then say "  ✗ compose 配置不合法"; exit 2; fi
say "  ✓ 目录 $DIR"
say "  ✓ compose 配置合法"

if [ "$MODE" = check ]; then
  step "当前状态（只读）"; show_status; exit 0
fi

if [ "$MODE" = rollback ]; then
  step "回滚"
  RID=$(id_of "$ROLLBACK_TAG")
  if [ -z "$RID" ]; then say "  ✗ 没有 $ROLLBACK_TAG，无从回滚"; exit 2; fi
  say "  回滚目标 $RID ($(rev_of "$RID"))"
  BEFORE=$(t 10 docker inspect "$CONTAINER" --format '{{.Image}}')
  t 10 docker tag "$ROLLBACK_TAG" "$REPO:rollback-prev" 2>/dev/null || true
  t 10 docker tag "$BEFORE" "$REPO:rollback-broken" 2>/dev/null || true
  ( cd "$DIR" && setsid nohup env IMAGE_TAG=rollback $COMPOSE up -d --no-deps --force-recreate app \
      > /tmp/artex-rollback.log 2>&1 < /dev/null & )
  wait_health || { say "  ✗ 回滚后仍不健康，日志:"; t 10 tail -20 /tmp/artex-rollback.log | sed 's/^/    /'; exit 1; }
  say "  ✓ 已回滚，坏的镜像打上 :rollback-broken 备查"
  show_status; exit 0
fi

step "升级前状态"
BEFORE_ID=$(t 10 docker inspect "$CONTAINER" --format '{{.Image}}')
BEFORE_REV=$(rev_of "$BEFORE_ID")
say "  运行中 $BEFORE_ID"
say "  revision ${BEFORE_REV:-未知}"

step "拉取 $REPO:latest"
if ! t 300 docker pull "$REPO:latest" 2>&1 | tail -3 | sed 's/^/  /'; then
  say "  ✗ 拉取失败，现网未动"; exit 3
fi
AFTER_ID=$(id_of "$REPO:latest")
AFTER_REV=$(rev_of "$REPO:latest")
say "  latest = $AFTER_ID"
say "  revision ${AFTER_REV:-未知}"

if [ "$BEFORE_ID" = "$AFTER_ID" ] && [ "$FORCE" -eq 0 ]; then
  say ""
  say "镜像没变（已经是最新构建），不重建。要强制重建加 --force。"
  show_status; exit 0
fi

step "留回滚点"
if [ -n "$BEFORE_ID" ] && [ "$BEFORE_ID" != "$AFTER_ID" ]; then
  t 15 docker tag "$BEFORE_ID" "$ROLLBACK_TAG" && say "  ✓ $BEFORE_ID → $ROLLBACK_TAG"
else
  say "  - 无需（无旧镜像或与目标相同）"
fi

step "重建 app（不碰 warp / postgres）"
( cd "$DIR" && setsid nohup $COMPOSE up -d --no-deps --force-recreate app \
    > /tmp/artex-upgrade.log 2>&1 < /dev/null & )
say "  已后台拉起"
if ! wait_health; then
  say ""
  say "  ✗ 240s 内未就绪 —— 回滚"
  t 10 tail -25 /tmp/artex-upgrade.log | sed 's/^/    /'
  if [ -n "$(id_of "$ROLLBACK_TAG")" ]; then
    ( cd "$DIR" && setsid nohup env IMAGE_TAG=rollback $COMPOSE up -d --no-deps --force-recreate app \
        > /tmp/artex-rollback.log 2>&1 < /dev/null & )
    wait_health && say "  ✓ 已回滚到 $ROLLBACK_TAG" || say "  ✗ 回滚也失败，需人工介入"
  fi
  exit 1
fi

step "验证"
VER=$(t 15 curl -s -m 10 "$HEALTH_URL")
say "  /api/health  $VER"
say "  期望 revision $AFTER_REV"
if printf '%s' "$VER" | grep -q "${AFTER_REV:-__none__}"; then
  say "  ✓ 版本一致"
else
  say "  ⚠️ 自报版本与镜像 revision 不符"
fi
t 20 docker logs "$CONTAINER" 2>&1 | grep -E '^[0-9]{4}/[0-9]{2}/[0-9]{2}.*(\[kb\]|\[cve\]|backend listening)' | tail -3 | sed 's/^/  /'
show_status

step "清理旧镜像"
KEEP=$(id_of "$REPO:latest")
for row in $(t 15 docker images "$REPO" --format '{{.Tag}}'); do
  case "$row" in
    latest|rollback) say "  保留 :$row"; continue ;;
  esac
  img="$REPO:$row"
  if [ "$(id_of "$img")" = "$KEEP" ]; then
    t 20 docker rmi "$img" >/dev/null 2>&1 && say "  ✓ 删掉重复标签 :$row（与 latest 同镜像）"
  else
    say "  保留 :$row（独立镜像）"
  fi
done
t 40 docker image prune -f 2>&1 | tail -1 | sed 's/^/  /'
say "  当前镜像:"
t 15 docker images "$REPO" --format '    {{.Tag}}  {{.ID}}  {{.CreatedSince}}'

say ""
say "升级完成。回滚用: ./upgrade.sh --rollback"
