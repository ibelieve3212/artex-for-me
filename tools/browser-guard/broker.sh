#!/bin/sh
# broker.sh —— 整个容器共享的**唯一**浏览器看护进程。
#
# 共享层级：不是 worker 级，是容器级。planner、worker、任何技能、任何会话，
# 连的都是这一个 Chrome 进程的 CDP 端点（默认 127.0.0.1:9222），各自
# new_context() 拿到隔离的 cookie/storage。一个进程、N 个上下文。
#
# 为什么必须由容器起、而不是让 agent 懒启动：agent 是并发的，第一个发现
# 「没有浏览器」的 agent 会自己起一个，第二个也会 —— 又回到 N 个浏览器。
# 由 start.sh 在看护下起一次，agent 只连不起，这个竞态就消失了。
#
# 崩了自动重拉：单进程是单点，一个页面把渲染进程打爆会带走整个浏览器。
# 这里退避重拉（2→4→8…最多 30 秒），agent 侧连不上就重试 connect。
set -u

SELF_DIR=$(cd "$(dirname "$0")" && pwd)
GUARD=$SELF_DIR/browser-guard
PORT=${BROWSER_GUARD_PORT:-9222}
MAX_DELAY=30

resolve_bin() {
	# 1) CloakBrowser 补丁版（优先，反检测用）
	for d in /state/home/.cloakbrowser/chromium-*/chrome /state/home/.cloakbrowser/*/chrome \
	         /root/.cloakbrowser/chromium-*/chrome /root/.cloakbrowser/*/chrome; do
		[ -x "$d" ] && { echo "$d"; return 0; }
	done
	# 2) PLAYWRIGHT_BROWSERS_PATH 指定的持久化目录（优先）
	if [ -n "${PLAYWRIGHT_BROWSERS_PATH:-}" ]; then
		for d in "$PLAYWRIGHT_BROWSERS_PATH"/chromium-*/chrome-linux*/chrome; do
			[ -x "$d" ] && { echo "$d"; return 0; }
		done
	fi
	# 3) 常见默认位置兜底（宿主机卷 /state/cache/ms-playwright → /ms-playwright → /root/.cache）
	for d in /state/cache/ms-playwright/chromium-*/chrome-linux*/chrome \
	         /ms-playwright/chromium-*/chrome-linux*/chrome \
	         /root/.cache/ms-playwright/chromium-*/chrome-linux*/chrome; do
		[ -x "$d" ] && { echo "$d"; return 0; }
	done
	return 1
}

BIN=$(resolve_bin) || {
	echo "[broker] 找不到浏览器二进制，共享浏览器不启动（agent 会回落到自己拉一个）" >&2
	exit 1
}

child=0
stopping=0
cleanup() {
	stopping=1
	[ "$child" -ne 0 ] && kill -TERM "$child" 2>/dev/null
	"$GUARD" stop >/dev/null 2>&1 || true
}
trap cleanup INT TERM

delay=2
# 回收循环：page/context 泄漏不会体现在进程数上，只体现在 RSS 上。
# 每 60s 跑一次 gc（关超时页 + 限页数 + 内存兜底），与浏览器生命周期解耦：
# 浏览器重启不影响这个循环，循环也不阻塞它。
#
# gc 之后必须跟一次 reap：gc 只管 broker 自己这个浏览器的页面，管不了
# 「agent 用 p.chromium.launch() 自己起的那一个」——那些进程 profile 在
# /tmp/playwright_chromiumdev_profile-*，绕过了 CDP 共享，各带一组
# renderer/GPU 抢 CPU。reap 会按 profile 认出它们并收掉（见 browser-guard
# 的规则 0）。以前 reap 只在测试脚本里跑过，线上等于没装。
GC_INTERVAL=${BROWSER_GUARD_GC_INTERVAL:-30}
# 空闲关停标记：browser-guard idle 在「连续 N 分钟无页面」时写 idle-until 并停掉浏览器，
# 这里读到就等标记到期再重拉，避免刚停就起、白折腾。
GUARD_DIR=${BROWSER_GUARD_DIR:-/run/browser-guard}
IDLE_FILE=$GUARD_DIR/idle-until
(
	while :; do
		sleep "$GC_INTERVAL"
		[ "$stopping" -eq 1 ] && break
		"$GUARD" gc >/dev/null 2>&1 || true
		"$GUARD" reap >/dev/null 2>&1 || true
		"$GUARD" idle >/dev/null 2>&1 || true
	done
) &
gcpid=$!

trap 'cleanup; kill -TERM "$gcpid" 2>/dev/null' INT TERM

while :; do
	[ "$stopping" -eq 1 ] && break
	if [ -r "$IDLE_FILE" ]; then
		_until=$(cat "$IDLE_FILE" 2>/dev/null || echo 0)
		case "$_until" in ''|*[!0-9]*) _until=0 ;; esac
		if [ "$_until" -gt "$(date +%s)" ]; then
			sleep 5
			continue
		fi
		rm -f "$IDLE_FILE" 2>/dev/null || true
	fi
	# 重启前清理共享 profile 的 HTTP/JS 缓存（Cache / Code Cache / GPUCache），
	# 保留 Cookie 与本地状态，避免 /run/browser-guard/profile 在容器可写层滚到几百 MB。
	_prof=${BROWSER_GUARD_PROFILE:-$GUARD_DIR/profile}
	rm -rf "$_prof/Default/Cache" "$_prof/Default/Code Cache" "$_prof/Default/GPUCache" "$_prof/ShaderCache" "$_prof/GrShaderCache" "$_prof/GraphiteDawnCache" 2>/dev/null || true
	echo "[broker] 启动共享浏览器: $BIN (port=$PORT)"
	"$GUARD" serve "$BIN" &
	child=$!
	wait "$child"
	code=$?
	child=0
	[ "$stopping" -eq 1 ] && break
	echo "[broker] 浏览器退出 (code=$code)，${delay}s 后重拉" >&2
	sleep "$delay"
	delay=$((delay * 2))
	[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
done

# 走到这里说明收到停止信号：把还挂着的浏览器进程组一起收掉，
# 否则 chrome 会变孤儿继续占内存（这正是「关掉了内存还在涨」的来源）。
"$GUARD" stop >/dev/null 2>&1 || true
kill -TERM "$gcpid" 2>/dev/null || true
echo "[broker] 已停止"
exit 0
