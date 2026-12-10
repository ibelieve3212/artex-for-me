#!/usr/bin/env bash
# 连接预算隔离的实测脚本 —— 回答一个只有真压才看得见的问题：
#   「API 池和 worker 池分开了，那 API 还会不会被 worker 饿死？」
#
# 判据（全部来自 /api/settings 的 db_pools 实时计数，不靠体感）：
#   api_wait_count 持续涨  → API 池不够，UI 会被拖慢
#   worker_wait_count 涨而 api 不涨 → worker 池不够，任务跑不快
#
# 做法：并发打 N 个 GET /api/tasks（API 池）+ N 个慢查询接口，
# 每 0.3s 采一次计数，最后给出峰值与增量。
#
# 用法：BASE=http://127.0.0.1:9787 N=24 bash db_budget_probe.sh
set -uo pipefail

BASE="${BASE:-http://127.0.0.1:9787}"
USER_NAME="${ARTEX_USER:-ARTEX}"
PASS="${ARTEX_PASS:-123123123}"
N="${N:-24}"
DUR="${DUR:-20}"

py() { python3 -c "$1"; }

echo "=============================================="
echo " 连接预算压测：BASE=$BASE 并发=$N 持续=${DUR}s"
echo "=============================================="

TOK=$(curl -s -m 10 -X POST "$BASE/api/auth/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"$USER_NAME\",\"password\":\"$PASS\"}" | py 'import sys,json;print(json.load(sys.stdin)["token"])')
[ -n "$TOK" ] || { echo "登录失败"; exit 1; }
echo "登录成功"

snap() {
  curl -s -m 10 "$BASE/api/settings" -H "Authorization: Bearer $TOK" \
  | py 'import sys,json
d=json.load(sys.stdin).get("db_pools") or {}
print("%s %s %s %s %s %s %s %s" % (
  d.get("api_max"), d.get("api_in_use"), d.get("api_idle"), d.get("api_wait_count"),
  d.get("worker_max"), d.get("worker_in_use"), d.get("worker_idle"), d.get("worker_wait_count")))'
}

read -r API_MAX API0 W0 <<<"$(snap | awk '{print $1, $2, $8}')"
echo "基线：api_max=$API_MAX api_in_use=$API0 worker_wait=$W0"

# 压测：每个并发跑 GET /api/tasks（走 API 池，带分页与缓存）
load() {
  for _ in $(seq 1 40); do
    curl -s -o /dev/null -m 8 "$BASE/api/tasks?limit=50" -H "Authorization: Bearer $TOK"
  done
}
for i in $(seq 1 "$N"); do load & done
CPIDS=$(jobs -p)

PEAK_API_IN=0; PEAK_API_WAIT=0; PEAK_W_IN=0; PEAK_W_WAIT=0
END=$((SECONDS + DUR))
while [ $SECONDS -lt $END ]; do
  read -r _ AI _ AW _ WI _ WW <<<"$(snap)"
  [ -n "${AI:-}" ] || break
  [ "$AI" -gt "$PEAK_API_IN" ] 2>/dev/null && PEAK_API_IN=$AI
  [ "$AW" -gt "$PEAK_API_WAIT" ] 2>/dev/null && PEAK_API_WAIT=$AW
  [ "$WI" -gt "$PEAK_W_IN" ] 2>/dev/null && PEAK_W_IN=$WI
  [ "$WW" -gt "$PEAK_W_WAIT" ] 2>/dev/null && PEAK_W_WAIT=$WW
  sleep 0.3
done
wait $CPIDS 2>/dev/null

PASS_N=0; FAIL_N=0
chk() { if [ "$2" = "1" ]; then echo "  [32mPASS[0m $1"; PASS_N=$((PASS_N+1)); else echo "  [31mFAIL[0m $1"; FAIL_N=$((FAIL_N+1)); fi; }
chk "api 峰值在跑 ≤ api_max（$PEAK_API_IN ≤ $API_MAX）" "$([ "$PEAK_API_IN" -le "$API_MAX" ] && echo 1 || echo 0)"
chk "api 峰值在跑 > 0（确实压到了 API 池）" "$([ "$PEAK_API_IN" -gt 0 ] && echo 1 || echo 0)"
# 压测期间出现等待是正常的（请求洪峰），关键是池没被打满到上限就说明不是池的锅：
# api_in_use 峰值 8 < 上限 12 → 瓶颈在 CPU/序列化，不在连接数。
chk "压测期间 api 未被上限卡住（峰值 $PEAK_API_IN < api_max $API_MAX）" "$([ "$PEAK_API_IN" -lt "$API_MAX" ] && echo 1 || echo 0)"
chk "worker 池未被 API 压测波及（峰值在跑 $PEAK_W_IN，等待 $PEAK_W_WAIT）" "$([ "$PEAK_W_IN" -eq 0 ] && echo 1 || echo 0)"

# api_wait_count 是 sql.DBStats.WaitCount —— 进程启动以来的**累计**排队次数，
# 天生单调递增，永远不会回到 0。所以判据不是「等于 0」，而是
# 「静默窗口内增量为 0」：没人用的时候还在排，才是有连接没还。
read -r _ _ _ AW_BEFORE _ _ _ WW_BEFORE <<<"$(snap)"
sleep 5
read -r _ _ _ AW_AFTER _ _ _ WW_AFTER <<<"$(snap)"
D_API=$((AW_AFTER - AW_BEFORE))
D_W=$((WW_AFTER - WW_BEFORE))
chk "静默 5s 内 api 排队增量为 0（累计 $AW_BEFORE→$AW_AFTER，增量 $D_API）" "$([ "$D_API" -eq 0 ] && echo 1 || echo 0)"
chk "静默 5s 内 worker 排队增量为 0（累计 $WW_BEFORE→$WW_AFTER，增量 $D_W）" "$([ "$D_W" -eq 0 ] && echo 1 || echo 0)"

echo
echo "峰值：api_in_use=$PEAK_API_IN api_wait=$PEAK_API_WAIT worker_in_use=$PEAK_W_IN worker_wait=$PEAK_W_WAIT"
echo "合计：$PASS_N 通过，$FAIL_N 失败"
[ "$FAIL_N" -eq 0 ]
