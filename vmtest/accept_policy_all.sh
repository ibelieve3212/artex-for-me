#!/usr/bin/env bash
# 运行期策略总验收：一个入口跑完四件事，输出直接贴给人看。
#
#   1. 部署事实：版本、启动日志（连接预算 / 命令闸门）
#   2. /api/settings 回显 + 实时闸门状态 + 两池实况
#   3. 无休止运行三态：落库 + 生效值（含全局熔断压过任务级）
#   4. 连接预算：压测增量 + worker 被占时 API 延迟
#
# 用法：EXPECT_IMAGE=f037dfc bash accept_policy_all.sh
# 依赖：accept_runtime.sh / db_budget_probe.sh / isolation_probe.sh 同目录
set -uo pipefail
cd "$(dirname "$0")"

echo
echo "########## 1+2+3. 部署事实 / 设置回显 / 无休止三态 ##########"
bash accept_runtime.sh
RC1=$?

echo
echo "########## 4a. 连接预算压测（排队增量） ##########"
N="${N:-16}" DUR="${DUR:-10}" bash db_budget_probe.sh
RC2=$?

echo
echo "########## 4b. 隔离验证（worker 被占时 API 延迟） ##########"
HOLD="${HOLD:-20}" SLEEP="${SLEEP:-5}" bash isolation_probe.sh
RC3=$?

echo
echo "##############################################"
echo " 总判定：accept_runtime=$RC1 db_budget=$RC2 isolation=$RC3（0=全过）"
echo "##############################################"
[ "$RC1" -eq 0 ] && [ "$RC2" -eq 0 ] && [ "$RC3" -eq 0 ]
