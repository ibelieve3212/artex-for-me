#!/usr/bin/env bash
# artex 运行期风控四项验收（在 VM 上跑，对着已部署容器）。
#
#   A. 版本与启动闸门日志（连接预算 / 命令闸门真的起来了）
#   B. /api/settings 六项 + db_pools 回显（值必须与配置一致）
#   C. 连接预算：两个池 max 分别是 12 / 36（只有拆池成功才可能）
#   D. 无休止运行三态：tasks.endless_run 的 NULL/true/false + 生效值
#
# 用法：
#   bash accept_runtime.sh                      # 全跑
#   BASE=http://127.0.0.1:9787 bash accept_runtime.sh
#
# 退出码：0 全过；1 有失败项。
set -uo pipefail

BASE="${BASE:-http://127.0.0.1:9787}"
USERNAME="${ARTEX_USER:-ARTEX}"
PASSWORD="${ARTEX_PASS:-123123123}"
PGDSN="${ARTEX_PG_DSN:-postgres://artex:FMwarp-2026-9xQm7TpL@172.31.88.5:5432/artex?sslmode=disable}"
PG_CONTAINER="${PG_CONTAINER:-artex-fm-pg}"
APP_CONTAINER="${APP_CONTAINER:-artex-for-me}"
EXPECT_IMAGE="${EXPECT_IMAGE:-947d53a}"

PASS=0; FAIL=0
ok()  { PASS=$((PASS+1)); printf '  \033[32mPASS\033[0m %s\n' "$*"; }
bad() { FAIL=$((FAIL+1)); printf '  \033[31mFAIL\033[0m %s\n' "$*"; }
chk() { if [ "$2" = "$3" ]; then ok "$1 = $3"; else bad "$1 期望[$3] 实际[$2]"; fi; }

# psql 直接吃 conninfo URL（DSN 里自带口令），不手拼主机/密码：
# 手拼过一次，URL 少一段 → 每条查询静默返回空，看起来像「列不存在」。
psqlq() { docker exec "$PG_CONTAINER" psql "$PGDSN" -qtA -c "$1" 2>/dev/null; }

jsonget() { python3 -c "import sys,json;d=json.load(sys.stdin);print(d.get('$1'))"; }

echo "=============================================="
echo " A. 版本与启动日志"
echo "=============================================="
HEALTH=$(curl -s -m 10 "$BASE/api/health")
VER=$(printf '%s' "$HEALTH" | jsonget version)
if [ -n "$VER" ] && [[ "$VER" == "$EXPECT_IMAGE"* ]]; then
  ok "版本 = $VER"
else
  bad "版本期望前缀 $EXPECT_IMAGE，实际 [$VER]"
fi
printf '%s' "$HEALTH" | grep -q '"ok":true' && ok "健康 ok=true" || bad "健康检查未通过: $HEALTH"

LOG_BUDGET=$(docker logs "$APP_CONTAINER" 2>&1 | grep -m1 '\[db\] 连接预算')
LOG_GATE=$(docker logs "$APP_CONTAINER" 2>&1 | grep -m1 '\[guard\] 全局命令闸门')
if grep -q 'API=12 worker=36 合计=48' <<<"$LOG_BUDGET"; then ok "连接预算日志: $LOG_BUDGET"; else bad "连接预算日志异常: ${LOG_BUDGET:-<缺失>}"; fi
if [ -n "$LOG_GATE" ]; then ok "命令闸门日志: $LOG_GATE"; else bad "命令闸门日志缺失"; fi

echo
echo "=============================================="
echo " B. /api/settings 回显"
echo "=============================================="
TOK=$(curl -s -m 10 -X POST "$BASE/api/auth/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"$USERNAME\",\"password\":\"$PASSWORD\"}" | jsonget token)
# jsonget 在没有 token 键时会把字面量 None 打出来（4 个字符），曾被当成"登录成功"，
# 后面所有需要鉴权的用例就以 401 静默跑完并记成 PASS。这里显式拦掉。
case "$TOK" in ""|None|null) bad "登录失败，拿不到 token"; echo; echo "中止：后续用例都需要登录"; exit 1;; esac
ok "登录成功（token ${#TOK} 字节）"

SETTINGS=$(curl -s -m 10 "$BASE/api/settings" -H "Authorization: Bearer $TOK")
echo "$SETTINGS" | python3 -c '
import sys, json
d = json.load(sys.stdin)
want = {"endless_run": False, "endless_allow": True, "cmd_concurrency": 8,
        "cmd_queue_limit": 0, "brute_force_block": True}
bad = 0
for k, v in want.items():
    if k not in d:
        print(f"  \033[31mFAIL\033[0m {k} 键缺失（接口回 null 的典型症状）"); bad += 1
    elif d[k] != v:
        print(f"  \033[31mFAIL\033[0m {k} 期望[{v}] 实际[{d[k]!r}]"); bad += 1
    else:
        print(f"  \033[32mPASS\033[0m {k} = {d[k]!r}")
lane = d.get("cmd_lane") or {}
lane_max = lane.get("max")
if lane_max == 8:
    print("  \033[32mPASS\033[0m cmd_lane.max = 8（实时闸门已挂上）")
else:
    print("  \033[31mFAIL\033[0m cmd_lane.max 期望 8 实际 " + repr(lane_max))
    bad += 1
sys.exit(1 if bad else 0)
' && PASS=$((PASS+6)) || { FAIL=$((FAIL+1)); }

echo
echo "=============================================="
echo " C. 连接预算：两个池各自的上限"
echo "=============================================="
echo "$SETTINGS" | python3 -c '
import sys, json
p = json.load(sys.stdin).get("db_pools") or {}
bad = 0
for key, want in (("api_max", 12), ("worker_max", 36)):
    got = p.get(key)
    if got == want:
        print(f"  \033[32mPASS\033[0m {key} = {got}")
    else:
        print(f"  \033[31mFAIL\033[0m {key} 期望[{want}] 实际[{got!r}]"); bad += 1
print("  实况 api=%s/%s worker=%s/%s api_wait=%s worker_wait=%s" % (
    p.get("api_in_use"), p.get("api_max"), p.get("worker_in_use"),
    p.get("worker_max"), p.get("api_wait_count"), p.get("worker_wait_count")))
sys.exit(1 if bad else 0)
' && PASS=$((PASS+2)) || FAIL=$((FAIL+1))

# 只有拆池成功，进程对 PG 的独立后端才会分两组上限；这里再核 PG 侧的 max_connections 余量。
MAXCONN=$(psqlq 'SHOW max_connections')
if [ -n "$MAXCONN" ] && [ "$MAXCONN" -gt 58 ]; then ok "PG max_connections=$MAXCONN，预算 48 留有余量"; else bad "PG max_connections=${MAXCONN:-?} 不足以容纳预算 48+10 余量"; fi

echo
echo "=============================================="
echo " D. 无休止运行：三态落库 + 生效值"
echo "=============================================="
COL=$(psqlq "SELECT data_type||'/'||is_nullable||'/default='||COALESCE(column_default,'<none>') FROM information_schema.columns WHERE table_name='tasks' AND column_name='endless_run'")
chk "tasks.endless_run 列定义" "$COL" "boolean/YES/default=<none>"

TID=$(curl -s -m 20 -X POST "$BASE/api/tasks" -H "Authorization: Bearer $TOK" -H 'Content-Type: application/json' \
  -d '{"description":"验收临时任务-endless","goal":"验收三态","timeout_seconds":60,"endless_run":true}' | jsonget id)
if [ -z "$TID" ] || [ "$TID" = "None" ]; then
  bad "创建任务失败，无法验三态"
else
  ok "创建任务 id=$TID（endless_run=true）"
  # 库里必须是 true，且 DTO 的生效值也是 true（全局允许时）
  DBV=$(psqlq "SELECT COALESCE(endless_run::text,'<NULL>') FROM tasks WHERE id=$TID")
  chk "落库 endless_run" "$DBV" "true"
  EFF=$(curl -s -m 10 "$BASE/api/tasks/$TID" -H "Authorization: Bearer $TOK" | jsonget endless_run_effective)
  chk "生效值 endless_run_effective" "$EFF" "True"

  # PATCH false
  P1=$(curl -s -m 10 -X PATCH "$BASE/api/tasks/$TID" -H "Authorization: Bearer $TOK" \
    -H 'Content-Type: application/json' -d '{"endless_run":false}' | jsonget endless_run_effective)
  chk "PATCH false 生效值" "$P1" "False"
  chk "PATCH false 落库" "$(psqlq "SELECT endless_run::text FROM tasks WHERE id=$TID")" "false"

  # PATCH null = 清空回「跟随全局默认」
  P2=$(curl -s -m 10 -X PATCH "$BASE/api/tasks/$TID" -H "Authorization: Bearer $TOK" \
    -H 'Content-Type: application/json' -d '{"endless_run":null}' | jsonget endless_run_effective)
  chk "PATCH null 生效值（跟随全局默认=false）" "$P2" "False"
  chk "PATCH null 落库回 NULL（不是 false）" "$(psqlq "SELECT COALESCE(endless_run::text,'<NULL>') FROM tasks WHERE id=$TID")" "<NULL>"

  curl -s -m 15 -X DELETE "$BASE/api/tasks/$TID" -H "Authorization: Bearer $TOK" >/dev/null || true
fi

echo
echo "=============================================="
printf '合计：\033[32m%d 通过\033[0m，\033[31m%d 失败\033[0m\n' "$PASS" "$FAIL"
echo "=============================================="
[ "$FAIL" -eq 0 ]
