#!/bin/bash
# ARTEX 磁盘回收 v2 —— 删除"一条命令就能重新拿回来"的内容，保留任务产出。
#
# 判据：能不能重新获取。能 → 删。不能 → 留。
#
# 删：
#   objects/pack      git 打包对象（任意父目录名，裸仓库/镜像都算）
#   *.git             裸仓库目录（整目录都是远端副本）
#   clones/ git-clone/ 源码副本
#   mirrors/ og_repos/ 仓库镜像
#   node_modules/     npm install 重建
#   layers/ blobs/    容器镜像层（docker pull 重建）
#   playwright-browsers/ npx playwright install 重建
#   *.tar.gz *.tgz *.zip（artifacts/ releases/ 下除外）
#
# 留（绝不删）：
#   cmd-output/ screenshots/ findings/ 报告、知识图谱、数据库、扫描结果
#   repos/ 只在长时间空闲时清（正在扫的源码）
#
# 用法：gc-redownloadable.sh [空闲分钟=3] [最小MB=5]
set -uo pipefail

T=/root/artex-warp/state/data/tasks
LOG=/var/log/artex-gc.log
IDLE=${1:-3}
MIN_MB=${2:-5}
FREED=0
DELETED=0

ts() { date '+%F %T'; }
log() { echo "$(ts) $*" >> "$LOG"; }

# ── 单实例锁（v3 修复）──────────────────────────────────────────────────────
# 两个 timer（5 分钟 / 1 分钟）都会拉起本脚本，而一轮 GC 在事故现场要跑好几分钟。
# 没有锁时实例不断叠加，每条都在跑 find/du，几分钟就把 4 核的 IO 打满 ——
# systemd、dockerd、WebUI 一起僵死，连 SSH 都进不去。拿不到锁说明上一轮还没完，
# 这一轮直接退出：GC 是后台回收，晚一轮没有任何影响。
LOCK=/run/artex-gc.lock
exec 9>"$LOCK" 2>/dev/null || exit 0
if ! flock -n 9; then
  log "跳过：上一轮 GC 仍在运行"
  exit 0
fi

# ── 日志自带上限（v3 修复）──────────────────────────────────────────────────
# 事故里这个日志被写到几百 MB，而 logrotate 自己也卡在 D 状态、没人能滚它。
# 按大小截断是最省事的兜底，别指望外部轮转。
cap_log() {
  [ -f "$LOG" ] || return 0
  local sz
  sz=$(stat -c %s "$LOG" 2>/dev/null) || return 0
  [ "${sz:-0}" -gt 5242880 ] 2>/dev/null || return 0
  tail -n 2000 "$LOG" > "$LOG.tmp" 2>/dev/null && mv "$LOG.tmp" "$LOG"
}
cap_log

# ── df 必须带超时（v3 修复）─────────────────────────────────────────────────
# 事故里 df 卡死过：挂载表上叠了几百个泄漏的 bind mount，df 会一直等。
# 读不到就放弃这一轮，别用一个假数字继续做删除判断。
avail_mb() {
  local v
  v=$(timeout 5 df --output=avail -m / 2>/dev/null | tail -1)
  case "$v" in
    ''|*[!0-9]*) return 1 ;;
  esac
  echo "$v"
}

size_mb() { du -sm "$1" 2>/dev/null | cut -f1 || echo 0; }

# 目录/文件在 N 分钟内完全没被动过才算空闲
idle_for() {
  ! find "$1" -newermt "-$2 minutes" -print -quit 2>/dev/null | grep -q .
}

# 安全删除
reap() {
  local p="$1" idle="${2:-$IDLE}" sz
  [ -e "$p" ] || return 0
  idle_for "$p" "$idle" || return 0
  sz=$(size_mb "$p")
  [ "${sz:-0}" -lt "$MIN_MB" ] && return 0
  if rm -rf "$p" 2>/dev/null; then
    FREED=$((FREED+sz)); DELETED=$((DELETED+1))
    log "  ${sz}MB  $p"
  fi
}

START=$(avail_mb) || { log "跳过：df 超时或不可读"; exit 0; }
log "=== 开始 空闲${IDLE}分 阈值${MIN_MB}MB 可用${START}MB ==="

for d in "$T"/*/; do
  [ -d "$d" ] || continue

  # 1. git 打包对象 —— 体积最大，任意父目录名
  while IFS= read -r p; do reap "$p"; done \
    < <(find "$d" -type d -path '*/objects/pack' 2>/dev/null)

  # 2. 裸仓库整目录（*.git）
  while IFS= read -r p; do reap "$p"; done \
    < <(find "$d" -type d -name '*.git' -prune 2>/dev/null)

  # 3. 源码副本与镜像
  while IFS= read -r p; do reap "$p"; done \
    < <(find "$d" -type d \( -name clones -o -name git-clone -o -name mirrors -o -name og_repos \) 2>/dev/null)

  # 4. 依赖与工具链
  while IFS= read -r p; do reap "$p"; done \
    < <(find "$d" -type d \( -name node_modules -o -name playwright-browsers \) -prune 2>/dev/null)

  # 5. 容器镜像层
  while IFS= read -r p; do reap "$p"; done \
    < <(find "$d" -type d \( -name layers -o -name blobs -o -name '*_layers' -o -name '*gitmirror*' \) 2>/dev/null)

  # 6. 正在扫描的源码仓库 —— 放宽到 90 分钟空闲才动
  while IFS= read -r p; do reap "$p" 90; done \
    < <(find "$d" -type d -name repos -prune 2>/dev/null)
done

# 7. 下载的压缩包（artifacts/releases 里的样本留 3 天）
while IFS= read -r p; do
  case "$p" in
    */artifacts/*|*/releases/*) reap "$p" 4320 ;;
    *)                          reap "$p" ;;
  esac
done < <(find "$T" -type f \( -name '*.tar.gz' -o -name '*.tgz' -o -name '*.tar.xz' -o -name '*.zip' \) 2>/dev/null)

# 8. 包管理器缓存
for c in /root/artex-warp/state/cache/pip \
         /root/artex-warp/state/cache/npm \
         /root/artex-warp/state/cache/ms-playwright-mcp; do
  [ -d "$c" ] && reap "$c" 60
done

END=$(avail_mb) || { log "=== 结束 可用空间读取失败 删除${DELETED}项 ==="; echo "deleted=$DELETED avail=unknown"; exit 0; }
log "=== 结束 可用$((END-START))MB 增量 删除${DELETED}项 可用${END}MB ==="
[ "$END" -lt 4000 ] && log "!!! 告警: 可用仅 ${END}MB"

echo "deleted=$DELETED avail=${END}MB delta=$((END-START))MB"
