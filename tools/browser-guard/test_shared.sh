#!/usr/bin/env bash
# test_shared.sh —— 共享浏览器 broker 的真实验证（在容器里跑）。
#
# 验的是用户要的那条：**所有 agent 共用一个浏览器**，不是一人一个。
#   1. broker 起来后，并发 3 个客户端都能连上（同一端点）
#   2. 浏览器进程树只有一份（进程数不随客户端数增长）
#   3. 各客户端上下文互相隔离（cookie 不串）
#   4. 重复 serve 不会起第二个（幂等）
#   5. stop 之后端口关闭、进程组清空
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
GUARD=$HERE/browser-guard
# 随机端口：固定端口会让上一轮残留的 broker 被误认为「已有实例」，
# 于是新 serve 直接返回 0、不持锁 —— 测试假红（曾经踩过）。
PORT=${BROWSER_GUARD_PORT:-$((20000 + RANDOM % 2000))}
export BROWSER_GUARD_PORT=$PORT
export BROWSER_GUARD_DIR=$(mktemp -d)
export BROWSER_GUARD_WAIT=30
PASS=0; FAIL=0
ok()  { echo "  [PASS] $*"; PASS=$((PASS+1)); }
bad() { echo "  [FAIL] $*"; FAIL=$((FAIL+1)); }

# 找浏览器二进制（与 broker.sh 同一套解析顺序）
echo "=== 0) 清掉历史残留浏览器 ==="
# 上一轮硬杀 / 测试中断会在容器里留下完整的浏览器树（每个 ~900MB）。
# 不清掉，后面的内存预算全被它们吃掉，gc 会误关页。
BROWSER_GUARD_MAX=0 BROWSER_GUARD_MIN_AGE=0 BROWSER_GUARD_RSS_MB=0 "$GUARD" reap 2>&1 | sed 's/^/    /'
sleep 1

BIN=""
for d in /root/.cloakbrowser/chromium-*/chrome /root/.cache/ms-playwright/chromium-*/chrome-linux*/chrome; do
  [ -x "$d" ] && BIN="$d"
done
[ -n "$BIN" ] || { echo "找不到浏览器二进制，测试跳过"; exit 1; }
echo "浏览器: $BIN"

echo "=== 1) 起 broker ==="
"$GUARD" serve "$BIN" >/tmp/broker.log 2>&1 &
BPID=$!
for i in $(seq 1 40); do
  "$GUARD" cdp >/dev/null 2>&1 && break
  sleep 0.5
done
EP=$("$GUARD" cdp) || { echo "broker 没起来"; tail -20 /tmp/broker.log; exit 1; }
echo "  CDP 端点: $EP"
ok "broker 就绪"

echo "=== 2) 幂等：再 serve 一次不应起第二个 ==="
"$GUARD" serve "$BIN"; RC=$?
[ "$RC" = "0" ] && ok "重复 serve 返回 0 且未起新实例" || bad "重复 serve rc=$RC"

echo "=== 3) 三个客户端并发连同一个浏览器 ==="
export NODE_PATH=$(npm root -g)
# 只等三个客户端，别用裸 wait —— broker 也是本 shell 的后台作业，
# 裸 wait 会一直阻塞在它身上（曾经卡死在这里）。
CPIDS=""
for L in A B C; do
  node "$HERE/test_shared.js" "$PORT" "$L" >"/tmp/cli-$L.log" 2>&1 &
  CPIDS="$CPIDS $!"
done
wait $CPIDS
for L in A B C; do
  echo "  --- 客户端 $L ---"
  sed 's/^/    /' "/tmp/cli-$L.log"
  grep -q ": OK" "/tmp/cli-$L.log" && ok "客户端 $L 上下文隔离" || bad "客户端 $L 失败"
done

echo "=== 4) 进程树只有一份 ==="
# 统计浏览器主进程（--remote-debugging-port 是本 broker 的标记）
# 只算浏览器主进程：renderer/zygote 会继承同一命令行里的 --remote-debugging-port，
# 不排除 --type= 就会把 N 个 renderer 当成 N 个浏览器（曾经把 6 个进程报成 6 个主进程）。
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
N_MAIN=$(count_main)
echo "  带本端口的浏览器主进程数: $N_MAIN"
[ "$N_MAIN" = "1" ] && ok "只有一个浏览器主进程" || bad "主进程数 $N_MAIN"
echo "  --- 进程树（浏览器自报）---"
"$GUARD" reap --dry-run | sed 's/^/    /'

echo "=== 5) 三个客户端断开后浏览器仍在（可复用，不用重启）==="
sleep 1
"$GUARD" cdp >/dev/null 2>&1 && ok "客户端全断后 broker 仍存活（下次直接连）" || bad "客户端断开后 broker 死了"
"$GUARD" status | sed 's/^/    /'

echo "=== 6) page 泄漏回收（gc）==="
# 泄漏形态：页开在默认上下文里、客户端断开也没关（daemon 风格 / 忘了 close）。
# 不能用 newContext() 造 —— 那类上下文会在客户端断开时被 Chrome 连带销毁，
# 测出来永远是 0 泄漏，回收机制等于没被验证过。
node "$HERE/leak.js" "$PORT" 6 >/tmp/leak.log 2>&1
sed 's/^/    /' /tmp/leak.log
sleep 1
NP_BEFORE=$("$GUARD" gc --dry-run --ttl 99999 --max-pages 999 2>/dev/null | sed -n 's/^page \([0-9]*\) 个.*/\1/p')
echo "  gc 之前 page 数: $NP_BEFORE"
[ "$NP_BEFORE" -gt 2 ] && ok "确实泄漏了 $NP_BEFORE 个页" || bad "没造出泄漏（$NP_BEFORE）"
echo "  --- gc --dry-run --max-pages 2 ---"
"$GUARD" gc --dry-run --max-pages 2 | sed 's/^/    /'
echo "  --- gc --max-pages 2（真关）---"
"$GUARD" gc --max-pages 2 | sed 's/^/    /'
sleep 1
NP_AFTER=$("$GUARD" gc --dry-run --ttl 99999 --max-pages 999 2>/dev/null | sed -n 's/^page \([0-9]*\) 个.*/\1/p')
echo "  gc 之后 page 数: $NP_AFTER"
[ "$NP_AFTER" -lt "$NP_BEFORE" ] && ok "page 数 $NP_BEFORE -> $NP_AFTER，泄漏被收回" || bad "page 数未下降"
[ "$NP_AFTER" -le 2 ] && ok "回到上限内（<=2）" || bad "仍超上限（$NP_AFTER）"
"$GUARD" cdp >/dev/null 2>&1 && ok "gc 后浏览器仍存活（只关页不杀进程）" || bad "gc 把浏览器弄死了"

# TTL 规则：所有页都已活过 0 秒
sleep 1
"$GUARD" gc --ttl 0 --max-pages 99 | sed 's/^/    /'
sleep 1
NP_TTL=$("$GUARD" gc --dry-run --ttl 99999 --max-pages 999 2>/dev/null | sed -n 's/^page \([0-9]*\) 个.*/\1/p')
echo "  TTL=0 之后 page 数: $NP_TTL"
[ "$NP_TTL" -le 1 ] && ok "TTL 规则把陈旧页清掉了" || bad "TTL 规则未生效（$NP_TTL）"

# 内存兜底：预算压到 1MB，所有页都应被判为超预算
"$GUARD" gc --ttl 99999 --max-pages 99 2>&1 | head -2 | sed 's/^/    /'
BROWSER_GUARD_RSS_MB=1 "$GUARD" gc --ttl 99999 --max-pages 99 --dry-run | sed 's/^/    /'

 echo "=== 7) stop 清干净 ==="
"$GUARD" stop
sleep 1
if "$GUARD" cdp >/dev/null 2>&1; then bad "stop 后端点仍在"; else ok "stop 后端点关闭"; fi
N_LEFT=$(count_main)
[ "$N_LEFT" = "0" ] && ok "进程组已清空" || bad "残留 $N_LEFT 个进程"

echo
echo "结果：$PASS 通过 / $FAIL 失败"
[ "$FAIL" = "0" ] || exit 1
