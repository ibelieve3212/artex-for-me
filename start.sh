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

# 禁止进程崩溃（如 Chromium V8 OOM）在 /app/core 吐出几百 MB~GB 的 core dump 撑爆容器可写层。
ulimit -c 0 2>/dev/null || true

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
# 统一 Playwright 浏览器目录：优先落到宿主机持久化卷 /state/cache/ms-playwright，
# 避免镜像与宿主机存两份，也不污染容器可写层；无 /state 卷时回退 /root/.cache/ms-playwright。
if [ -z "${PLAYWRIGHT_BROWSERS_PATH:-}" ]; then
	if [ -d /state/cache ] && [ -w /state/cache ]; then
		PLAYWRIGHT_BROWSERS_PATH=/state/cache/ms-playwright
	elif [ -d /root/.cache/ms-playwright ]; then
		PLAYWRIGHT_BROWSERS_PATH=/root/.cache/ms-playwright
	fi
fi
if [ -n "${PLAYWRIGHT_BROWSERS_PATH:-}" ]; then
	export PLAYWRIGHT_BROWSERS_PATH
	mkdir -p "$PLAYWRIGHT_BROWSERS_PATH" 2>/dev/null || true
	# 首次启动或 Playwright 升级时，自动确保持久化目录里有匹配当前版本的唯一一份 Chromium，
	# 装完顺手清掉旧修订版目录，防止多版本并存占盘。
	if command -v node >/dev/null 2>&1; then
		_pw_root=$(npm root -g 2>/dev/null || true)
		_pw_bin=$(node -e "try{console.log(require('${_pw_root}/playwright').chromium.executablePath())}catch(e){}" 2>/dev/null || true)
		if [ -n "$_pw_bin" ] && [ ! -x "$_pw_bin" ]; then
			echo "[artex] 持久化目录缺少匹配 Chromium ($_pw_bin)，正在安装到 $PLAYWRIGHT_BROWSERS_PATH ..."
			PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=0 node "${_pw_root}/playwright/cli.js" install chromium || true
		fi
		if [ -n "$_pw_bin" ] && [ -x "$_pw_bin" ]; then
			# 把持久化目录里的 Chromium 暴露到 PATH（/usr/local/bin），
			# 让 worker 执行 which chromium/google-chrome 时直接命中，
			# 避免它以为没装浏览器而跑 apt install chromium 撑爆容器可写层。
			if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then
				for _alias in chromium chromium-browser google-chrome chrome; do
					ln -sf "$_pw_bin" "/usr/local/bin/$_alias" 2>/dev/null || true
				done
			fi
			# 提取当前修订目录名（如 chromium-1259），清理同目录下过期的旧 chromium-* / chromium_headless_shell-*
			_keep_rev=$(printf '%s' "$_pw_bin" | sed -n 's|.*/\(chromium-[0-9][0-9]*\)/.*|\1|p')
			_keep_shell=""
			[ -n "$_keep_rev" ] && _keep_shell="chromium_headless_shell-${_keep_rev#chromium-}"
			if [ -n "$_keep_rev" ]; then
				for _old in "$PLAYWRIGHT_BROWSERS_PATH"/chromium-* "$PLAYWRIGHT_BROWSERS_PATH"/chromium_headless_shell-*; do
					[ -d "$_old" ] || continue
					_b=$(basename "$_old")
					if [ "$_b" != "$_keep_rev" ] && [ "$_b" != "$_keep_shell" ]; then
						echo "[artex] 清理旧版浏览器目录: $_old"
						rm -rf "$_old" 2>/dev/null || true
					fi
				done
			fi
		fi
	fi
fi
PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
export PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD
if [ -z "${PIP_NO_CACHE_DIR:-}" ]; then
	PIP_NO_CACHE_DIR=1
	export PIP_NO_CACHE_DIR
fi

# 根据容器 cgroup 内存限额自动设置 GOMEMLIMIT（仅在用户未显式配置时生效）。
# 为什么必须做：Go 默认按 100% GOGC 扩容，在 2G–4G 容器里还要与共享 Chromium、
# worker 子进程共用内存；没有软上限时 Go 堆很容易冲到 700–900MB，把整容器顶进 OOM。
# 小内存容器（<=2.5GiB）取 30%（2G → 614MiB），其余容器取 45%（最低 256MiB），
# 让 Go 运行时在撞墙前主动 GC，给 Chromium 与并发子进程留出安全缓冲。
if [ -z "${GOMEMLIMIT:-}" ]; then
	_cg_lim=""
	if [ -r /sys/fs/cgroup/memory.max ]; then
		_cg_lim=$(cat /sys/fs/cgroup/memory.max 2>/dev/null || true)
	elif [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ]; then
		_cg_lim=$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null || true)
	fi
	case "$_cg_lim" in
		''|*[!0-9]*) _cg_lim="" ;;
	esac
	# 过滤掉 cgroup v1 无限制哨兵（~2^63）与异常小值（< 512MiB）
	if [ -n "$_cg_lim" ] && [ "$_cg_lim" -ge 536870912 ] && [ "$_cg_lim" -lt 1125899906842624 ]; then
		_cg_mb=$(( _cg_lim / 1048576 ))
		if [ "$_cg_mb" -le 2560 ]; then
			_go_lim_mb=$(( _cg_mb * 30 / 100 ))
		else
			_go_lim_mb=$(( _cg_mb * 45 / 100 ))
		fi
		[ "$_go_lim_mb" -lt 256 ] && _go_lim_mb=256
		GOMEMLIMIT="${_go_lim_mb}MiB"
		export GOMEMLIMIT
		echo "[artex] 自动设置 GOMEMLIMIT=${GOMEMLIMIT} (cgroup limit=${_cg_mb}MiB)"
	fi
fi

# 清理 artex 异常退出/OOM 后被过继给 PID 1 的孤儿任务进程。
# 后台扫描脚本（cd /app/data/tasks/... && python3 scan.py）、tor --RunAsDaemon、
# 残留 Xvfb、绕过 CDP 的 Playwright 进程在 artex 崩掉后不会自动消失，而是挂在 PID 1
# 下越攒越多。注意这类脚本的 cmdline 往往只是 "python3 scan.py"，路径在 /proc/<pid>/cwd
# 里，因此必须同时检查 cwd 和 cmdline。
# 只在容器环境（PID 1 是本脚本）执行，避免误伤非容器宿主机上的其他服务。
reap_orphans() {
	[ "$$" -eq 1 ] || return 0
	for _p in /proc/[0-9]*; do
		_pid=${_p#/proc/}
		[ "$_pid" -eq 1 ] && continue
		[ "$broker" -ne 0 ] && [ "$_pid" -eq "$broker" ] && continue
		[ -r "$_p/stat" ] && [ -r "$_p/cmdline" ] || continue
		_cmd=$(tr '\0' ' ' < "$_p/cmdline" 2>/dev/null || true)
		[ -n "$_cmd" ] || continue
		# 保留共享浏览器 broker 及其子进程（profile 在 /run/browser-guard/profile）
		case "$_cmd" in
			*"/tools/browser-guard/broker.sh"*|*"/run/browser-guard/profile"*|*"chrome_crashpad_handler"*) continue ;;
		esac
		_cwd=$(readlink "$_p/cwd" 2>/dev/null || true)
		_ppid=$(awk '{print $4}' "$_p/stat" 2>/dev/null || echo 0)
		# 1) 工作目录位于任务工作区或会话工作区（/app/data/tasks/、/app/data/sessions/）的残留进程
		case "$_cwd" in
			"/app/data/tasks/"*|"/app/data/sessions/"*|"/tmp/tor"*)
				kill -KILL "$_pid" 2>/dev/null || true
				continue
				;;
		esac
		# 2) 命令行指向任务/会话目录、绕过共享 CDP 的 Playwright、Xvfb、独立 tor 守护进程
		# 3) 挂死的 openssl / tail -f 孤儿（PPID=1）
		case "$_cmd" in
			*"/app/data/tasks/"*|*"/app/data/sessions/"*|*"playwright_chromiumdev_profile"*|*"playwright/driver"*|"Xvfb "*|*"/usr/bin/xvfb-run"*|"tor "*|*"/usr/bin/tor "*)
				kill -KILL "$_pid" 2>/dev/null || true
				;;
			"openssl "*|"tail -n 0 -f "*)
				[ "$_ppid" -eq 1 ] && kill -KILL "$_pid" 2>/dev/null || true
				;;
		esac
	done
}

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
			echo "[artex] 异常退出 (code=$code)，清理残留孤儿进程并在 ${delay}s 后重启" >&2
			reap_orphans
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
