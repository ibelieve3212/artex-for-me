#!/usr/bin/env bash
# 一键安装 / 升级加固版 GC 脚本与 systemd timer。可重复执行（幂等）。
#
# 为什么需要它：这两个脚本跑在宿主上，不在应用镜像里 —— 重新编译镜像不会
# 影响 /usr/local/bin 下的副本。想让"部署完就是加固版"，只能由这一步落地。
#
# 用法：sudo ./install.sh
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

[ "$(id -u)" -eq 0 ] || { echo "需要 root 执行" >&2; exit 1; }
command -v flock >/dev/null 2>&1 || { echo "缺少 flock（util-linux 包）" >&2; exit 1; }
command -v systemctl >/dev/null 2>&1 || { echo "需要 systemd" >&2; exit 1; }

BIN=/usr/local/bin
UNIT=/etc/systemd/system
DOC=/usr/local/share/artex-gc

# 先做语法检查，别把装完才发现语法错的脚本放进 /usr/local/bin。
for s in gc-redownloadable.sh emergency-gc.sh; do
  bash -n "$s" || { echo "语法错误：$s" >&2; exit 1; }
done

TARGET=$(sed -n 's|^T=\(.*\)/tasks$|\1|p' gc-redownloadable.sh | head -1)
if [ -n "${TARGET:-}" ] && [ ! -d "$TARGET/tasks" ]; then
  echo "[!] 警告：gc-redownloadable.sh 的目标目录不存在：$TARGET/tasks"
  echo "    继续安装，但 GC 将什么也清不到。确认 T= 写的是当前在用的部署。"
fi

install -d -m 0755 "$DOC"
install -m 0644 README.md "$DOC/README.md"

install -m 0755 gc-redownloadable.sh "$BIN/gc-redownloadable.sh"
install -m 0755 emergency-gc.sh     "$BIN/emergency-gc.sh"

install -m 0644 artex-gc.service            "$UNIT/artex-gc.service"
install -m 0644 artex-gc.timer              "$UNIT/artex-gc.timer"
install -m 0644 artex-gc-emergency.service  "$UNIT/artex-gc-emergency.service"
install -m 0644 artex-gc-emergency.timer    "$UNIT/artex-gc-emergency.timer"

systemctl daemon-reload
systemctl enable --now artex-gc.timer artex-gc-emergency.timer

echo
echo "[+] 安装完成。当前状态："
systemctl list-timers 'artex-gc*' --no-pager || true
echo
echo "    验证互斥：同时手工跑两个，第二个应立刻退出并在日志里写「跳过」"
echo "      /usr/local/bin/gc-redownloadable.sh 1 1 &"
echo "      /usr/local/bin/gc-redownloadable.sh 1 1"
echo "      tail -5 /var/log/artex-gc.log"
