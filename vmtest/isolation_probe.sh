#!/usr/bin/env bash
# 隔离的真正命题：worker 池被任务占满时，API 还通不通？
#
# 不靠猜 —— 直接在工作池上跑 12 条 `pg_sleep(6)`（worker 池上限 36，
# 这里占住 12 条不停），同时打 /api/tasks 量延迟。若两池没分开，
# API 会跟 worker 抢同一批连接，P99 直接飙到秒级甚至超时。
#
# 用法：BASE=http://127.0.0.1:9787 HOLD=12 SLEEP=6 bash isolation_probe.sh
set -uo pipefail

BASE="${BASE:-http://127.0.0.1:9787}"
USER_NAME="${ARTEX_USER:-ARTEX}"
PASS="${ARTEX_PASS:-123123123}"
PG="${PG_CONTAINER:-artex-fm-pg}"
DSN="${PG_DSN:-postgres://artex:FMwarp-2026-9xQm7TpL@172.31.88.5:5432/artex?sslmode=disable}"
HOLD="${HOLD:-12}"
SLP="${SLEEP:-6}"

echo "=============================================="
echo " 隔离验证：占住 $HOLD 条工作池连接 ${SLP}s，同时量 API 延迟"
echo "=============================================="
echo "未占用连接：$(docker exec "$PG" psql "$DSN" -qtA -c 'SELECT count(*) FROM pg_stat_activity WHERE datname=$$artex$$')"

TOK=$(curl -s -m 10 -X POST "$BASE/api/auth/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"$USER_NAME\",\"password\":\"$PASS\"}" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])')
[ -n "$TOK" ] || { echo "登录失败"; exit 1; }

# 先量一次空闲基线
t0=$(date +%s%N)
curl -s -o /dev/null -m 15 "$BASE/api/tasks?limit=50" -H "Authorization: Bearer $TOK"
t1=$(date +%s%N)
BASE_MS=$(( (t1 - t0) / 1000000 ))
echo "空闲基线：/api/tasks ${BASE_MS}ms"

# 占住工作池：HOLD 条 pg_sleep 同时在跑
for _ in $(seq 1 "$HOLD"); do
  docker exec -d "$PG" psql "$DSN" -qc "SELECT pg_sleep($SLP)" >/dev/null 2>&1
done
sleep 1
echo "已占用连接：$(docker exec "$PG" psql "$DSN" -qtA -c 'SELECT count(*) FROM pg_stat_activity WHERE datname=$$artex$$')"

# 占用期间量延迟：打 8 次，取最慢
WORST=0; OK=0
for _ in $(seq 1 8); do
  t0=$(date +%s%N)
  curl -s -o /dev/null -m 15 "$BASE/api/tasks?limit=50" -H "Authorization: Bearer $TOK" && OK=$((OK+1))
  t1=$(date +%s%N)
  ms=$(( (t1 - t0) / 1000000 ))
  [ "$ms" -gt "$WORST" ] && WORST=$ms
done

PASS_N=0; FAIL_N=0
chk() { if [ "$2" = "1" ]; then printf "  [32mPASS[0m %s
" "$1"; PASS_N=$((PASS_N+1)); else printf "  [31mFAIL[0m %s
" "$1"; FAIL_N=$((FAIL_N+1)); fi; }

chk "占用期间 API 全部返回成功（$OK/8）" "$([ "$OK" -eq 8 ] && echo 1 || echo 0)"
chk "占用期间最慢一次 < 3000ms（实际 ${WORST}ms）" "$([ "$WORST" -lt 3000 ] && echo 1 || echo 0)"
chk "占用期间最慢一次 < 空闲基线×10+1000ms（基线 ${BASE_MS}ms，实际 ${WORST}ms）" \
    "$([ "$WORST" -lt $(( BASE_MS * 10 + 1000 )) ] && echo 1 || echo 0)"

docker exec "$PG" psql "$DSN" -qtA -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='artex' AND query LIKE 'SELECT pg_sleep%'" >/dev/null 2>&1

echo
echo "空闲基线 ${BASE_MS}ms → 占用期间最慢 ${WORST}ms（$HOLD 条 worker 连接被占）"
echo "合计：$PASS_N 通过，$FAIL_N 失败"
[ "$FAIL_N" -eq 0 ]
