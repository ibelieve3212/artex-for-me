#!/usr/bin/env bash
# verify_contract.sh —— 验「所有 agent 只连不起」这条约定在镜像里真的能走通。
#
# 三件事：
#   1. broker 起来后，playwright-cli 用 --cdp-endpoint 能连上（CLI 这条路）
#   2. connect_over_cdp 的客户端并发进来，浏览器主进程数不变
#   3. 客户端各自 close 之后，page 数回落、RSS 回落（不复用就漏）
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
GUARD=$HERE/browser-guard
PORT=${BROWSER_GUARD_PORT:-$((22000 + RANDOM % 1000))}
export BROWSER_GUARD_PORT=$PORT
export BROWSER_GUARD_DIR=$(mktemp -d)
PASS=0; FAIL=0
ok()  { echo "  [PASS] $*"; PASS=$((PASS+1)); }
bad() { echo "  [FAIL] $*"; FAIL=$((FAIL+1)); }

BIN=""
for d in /root/.cloakbrowser/chromium-*/chrome /root/.cache/ms-playwright/chromium-*/chrome-linux*/chrome; do
  [ -x "$d" ] && BIN="$d"
done
[ -n "$BIN" ] || { echo "找不到浏览器"; exit 1; }

echo "=== 起 broker ==="
"$GUARD" serve "$BIN" >/tmp/broker.log 2>&1 &
for i in $(seq 1 40); do "$GUARD" cdp >/dev/null 2>&1 && break; sleep 0.5; done
EP=$("$GUARD" cdp) || { tail -20 /tmp/broker.log; exit 1; }
echo "  端点: $EP"

count_pages() { "$GUARD" gc --dry-run --ttl 99999 --max-pages 999 2>/dev/null | sed -n 's/^page \([0-9]*\) 个.*/\1/p'; }
count_main() {
  local n=0 p cl
  for p in /proc/[0-9]*; do
    cl=$(tr '\0' ' ' < "$p/cmdline" 2>/dev/null) || continue
    case "$cl" in
      *"remote-debugging-port=$PORT"*) case "$cl" in *--type=*) ;; *) n=$((n+1)) ;; esac ;;
    esac
  done
  echo $n
}
rss() { "$GUARD" gc --dry-run 2>/dev/null | sed -n 's/.*浏览器 RSS \([0-9]*\)MB.*/\1/p'; }

echo "=== 1) playwright-cli 走配置文件里的 cdpEndpoint ==="
# playwright-cli 没有 --cdp-endpoint 参数（实测 Unknown option），只认配置文件。
printf '{"browser":{"cdpEndpoint":"%s"}}' "$EP" > /tmp/cli.json
OUT=$(playwright-cli --config /tmp/cli.json open about:blank 2>&1); RC=$?
echo "$OUT" | head -4 | sed 's/^/    /'
if [ "$RC" = "0" ]; then ok "playwright-cli 连上了共享浏览器"; else bad "playwright-cli rc=$RC"; fi
N_AFTER_CLI=$(count_main)
[ "$N_AFTER_CLI" = "1" ] && ok "CLI 连上后主进程仍是 1 个" || bad "主进程数 $N_AFTER_CLI"
playwright-cli close >/dev/null 2>&1 || true

echo "=== 2) 三个客户端并发，主进程数不变 ==="
export NODE_PATH=$(npm root -g)
CPIDS=""
for L in A B C; do node "$HERE/test_shared.js" "$PORT" "$L" >"/tmp/c-$L.log" 2>&1 & CPIDS="$CPIDS $!"; done
wait $CPIDS
N=$(count_main)
echo "  主进程数: $N"
[ "$N" = "1" ] && ok "并发三个客户端，仍然只有一个浏览器" || bad "主进程数 $N"

echo "=== 3) 用完不关会漏，关了会回落 ==="
BASE_RSS=$(rss); BASE_PAGES=$(count_pages)
echo "  基线: page=$BASE_PAGES RSS=${BASE_RSS}MB"
node "$HERE/leak.js" "$PORT" 6 >/dev/null 2>&1
sleep 1
LEAK_PAGES=$(count_pages); LEAK_RSS=$(rss)
echo "  泄漏后: page=$LEAK_PAGES RSS=${LEAK_RSS}MB"
[ "$LEAK_PAGES" -gt "$BASE_PAGES" ] && ok "不关页确实会累积（$BASE_PAGES -> $LEAK_PAGES）" || bad "没累积"
"$GUARD" gc --max-pages 2 >/dev/null 2>&1
sleep 1
echo "  gc 后: page=$(count_pages) RSS=$(rss)MB"
[ "$(count_pages)" -le 2 ] && ok "gc 收回泄漏页" || bad "gc 未生效"

echo "=== 收尾 ==="
"$GUARD" stop >/dev/null 2>&1
sleep 1
[ "$(count_main)" = "0" ] && ok "stop 后无残留浏览器" || bad "有残留"
echo
echo "结果：$PASS 通过 / $FAIL 失败"
[ "$FAIL" = "0" ] || exit 1
