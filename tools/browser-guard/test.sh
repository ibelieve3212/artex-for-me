#!/usr/bin/env bash
# test.sh —— browser-guard 的真实验证。在容器里跑（需要 /proc + flock）。
#
# 验四件事：
#   1. 槽位空时能拿到锁并 exec 成功
#   2. 槽位被占时第二个启动会被挡住（退出码 75，不是静默起第二个）
#   3. 第一个退出后锁自动释放（证明锁是随浏览器进程存活，不是随 wrapper）
#   4. reap 能把超出槽位数 / 超出内存预算的浏览器进程组杀干净
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
GUARD=$HERE/browser-guard
export BROWSER_GUARD_DIR=$(mktemp -d)
export BROWSER_GUARD_MAX=1
export BROWSER_GUARD_WAIT=0     # 抢不到立刻失败，测试不想等
PASS=0; FAIL=0
ok()   { echo "  [PASS] $*"; PASS=$((PASS+1)); }
bad()  { echo "  [FAIL] $*"; FAIL=$((FAIL+1)); }

echo "=== 1) 槽位空：能拿到并 exec ==="
"$GUARD" run /bin/sleep 2 &
P1=$!
sleep 0.7
if "$GUARD" status | grep -q "BUSY"; then ok "启动后 status 显示 BUSY"; else bad "status 没显示 BUSY"; fi
echo "  --- status 输出 ---"; "$GUARD" status | sed 's/^/    /'

echo "=== 2) 槽位被占：第二个被挡住 ==="
OUT=$("$GUARD" run /bin/sleep 2 2>&1); RC=$?
if [ "$RC" = "75" ]; then ok "退出码 75（EX_TEMPFAIL）"; else bad "退出码 $RC，期望 75"; fi
echo "  --- 拒绝时的原话 ---"; echo "$OUT" | sed 's/^/    /'
if echo "$OUT" | grep -q "没有空槽"; then ok "提示语是「没有空槽」"; else bad "提示语不对"; fi

echo "=== 3) 第一个退出后锁自动释放 ==="
wait $P1 2>/dev/null
sleep 0.3
if "$GUARD" status | grep -q "free"; then ok "进程退出后 slot 变 free（锁随 fd 释放）"; else bad "进程退出后 slot 仍 BUSY（锁泄漏）"; fi
"$GUARD" run /bin/true; RC=$?
if [ "$RC" = "0" ]; then ok "释放后能再次启动"; else bad "释放后仍启动失败 rc=$RC"; fi

echo "=== 4) reap：超出槽位数的浏览器组被杀 ==="
export BROWSER_GUARD_MIN_AGE=0
export BROWSER_GUARD_RSS_MB=100000   # 内存预算放开，只验「超槽位数」这条规则
# 造 3 个假浏览器：每个必须是**独立进程组**，否则会像真实场景一样被合成一组
# （最初用 bash -c ... & 全落在同一个 pgid，结果只算出 1 个浏览器，测试假绿）。
# python 自己 setsid + execv，每个就是独立会话/进程组。
FAKE=$BROWSER_GUARD_DIR/chrome
cat > "$FAKE" <<'SH'
#!/bin/sh
python3 -c "import time;x=' '*60000000;time.sleep(60)"
SH
chmod +x "$FAKE"
for i in 1 2 3; do
  python3 -c "import os,sys;os.setsid();os.execv(sys.argv[1],[sys.argv[1]])" "$FAKE" &
  sleep 0.5
done
sleep 1

count_groups() { "$GUARD" reap --dry-run | sed -n 's/^浏览器进程组 \([0-9]*\) 个.*/\1/p'; }
N_BEFORE=$(count_groups)
echo "  --- reap 之前 ---"; "$GUARD" reap --dry-run | sed 's/^/    /'
echo "  浏览器进程组（前）: $N_BEFORE"
echo "  --- 真 reap ---"; "$GUARD" reap | sed 's/^/    /'
sleep 0.5
N_AFTER=$(count_groups)
echo "  浏览器进程组（后）: $N_AFTER"
if [ "${N_BEFORE:-0}" -gt "${N_AFTER:-0}" ]; then ok "进程组 $N_BEFORE -> $N_AFTER，确实回收了"; else bad "进程组没变（$N_BEFORE）"; fi
if [ "${N_AFTER:-9}" -le "$BROWSER_GUARD_MAX" ]; then ok "剩 $N_AFTER 组，符合 MAX=$BROWSER_GUARD_MAX"; else bad "剩 $N_AFTER 组，超过 MAX"; fi

echo
echo "结果：$PASS 通过 / $FAIL 失败"
[ "$FAIL" = "0" ] || exit 1
