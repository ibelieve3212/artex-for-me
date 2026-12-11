#!/bin/sh
# ARTEX 守护启动脚本（Linux / macOS / Docker ENTRYPOINT）
#
# 用法：
#   ./start.sh                       前台运行（Ctrl-C 停止）
#   nohup ./start.sh >artex.log 2>&1 &   后台常驻
#   ./start.sh -addr :9000           额外参数原样透传给 artex
#
# 它只做一件事：把 artex 跑起来，进程退出后按退出码决定要不要再拉起。
#
#   0      用户正常停止        → 退出循环
#   75     程序请求重启        → 立刻重跑（页面点了"一键更新"或"回滚"）
#   其他   崩溃                → 退避后重跑（1→2→4…最多 60 秒）
#
# 刻意不在这里做下载、SHA256 校验或换装：那些逻辑在 sh 和 bat 上要写两套，
# 而它们恰恰是最不能出错的一环——一旦换上跑不起来的二进制，本脚本会忠实地
# 反复拉起它，用户只能上机器手工救。所以校验/换装全部留在 Go 里（selfupdate 包），
# 由 artex 自己在启动时完成，脚本保持傻瓜化。
set -u

cd "$(dirname "$0")" || exit 1

BIN=./artex
[ -x "$BIN" ] || { echo "[artex] 找不到可执行文件 $BIN" >&2; exit 1; }

RESTART_CODE=75
MAX_DELAY=60

child=0
broker=0
stopping=0

# 共享浏览器看护进程（容器级单实例）。
#
# 必须在 artex 之前起：agent 是并发的，第一个发现「没有浏览器」的会自己拉一个，
# 第二个也会 —— 结果又是 N 个 Chrome 抢内存。由这里起一次、agent 只连不起，
# 竞态就没了。整个容器（planner / 所有 worker / 所有技能）共用同一个 CDP 端点。
# 没有这个脚本（比如非容器部署）就跳过，行为与以前一致。
BROKER=./tools/browser-guard/broker.sh
# 固定 Playwright 的浏览器目录。容器里设了 XDG_CACHE_HOME=/state/cache，
# Playwright 据此把浏览器装到 /state/cache/ms-playwright；而镜像、broker.sh 和
# chrome-guard 找的都是 /root/.cache/ms-playwright —— 结果是同一台机器装两份
# chromium（每份 300MB+），agent 自己 launch 时还可能用到跟 broker 不同的构建。
# 这里统一到镜像自带那份，新装的也落在同一处。
if [ -z "${PLAYWRIGHT_BROWSERS_PATH:-}" ] && [ -d /root/.cache/ms-playwright ]; then
	PLAYWRIGHT_BROWSERS_PATH=/root/.cache/ms-playwright
	export PLAYWRIGHT_BROWSERS_PATH
fi
if [ -x "$BROKER" ]; then
	"$BROKER" &
	broker=$!
fi

# 转发停止信号给 artex 本体。
#
# Docker 下这是必需的：docker stop 只把 SIGTERM 发给 PID 1（也就是本脚本），
# 不会发给子进程。不转发的话 artex 收不到信号、做不了优雅关闭，10 秒后被 SIGKILL
# 硬杀，正在跑的任务直接断在半路。
forward() {
	stopping=1
	if [ "$child" -ne 0 ]; then
		kill -TERM "$child" 2>/dev/null || true
	fi
	# 浏览器也要跟着走：它是本脚本的孙子进程，收不到 docker stop 的信号。
	if [ "$broker" -ne 0 ]; then
		kill -TERM "$broker" 2>/dev/null || true
	fi
}
trap forward INT TERM

delay=1
while :; do
	"$BIN" "$@" &
	child=$!

	# 信号会打断 wait 并让它返回 >128。此时子进程其实还在做优雅关闭，
	# 必须再 wait 一次才能拿到它真正的退出码。
	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		wait "$child"
		code=$?
	fi
	child=0

	if [ "$stopping" -eq 1 ]; then
		echo "[artex] 已停止"
		[ "$broker" -ne 0 ] && wait "$broker" 2>/dev/null
		exit 0
	fi

	case "$code" in
		0)
			echo "[artex] 正常退出"
			exit 0
			;;
		"$RESTART_CODE")
			# 更新/回滚已就绪：重跑后 artex 会在启动时完成换装（见 selfupdate.Bootstrap）。
			echo "[artex] 请求重启（应用新版本）…"
			delay=1
			;;
		*)
			echo "[artex] 异常退出 (code=$code)，${delay}s 后重启" >&2
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
