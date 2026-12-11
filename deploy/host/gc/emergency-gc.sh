#!/bin/bash
# 可用空间低于 3GB 时，把所有 60 秒没动过的可再获取内容全部清掉。
#
# 本脚本只做「判断」，不自己拿锁；真正干活的是 gc-redownloadable.sh，锁在那边拿。
# 这样 1 分钟一次的 timer 可以放心反复拉起它：上一轮还没结束时，主脚本的
# flock 会让这一次立刻空转退出，不会再叠加一批 find/du（见 gc-redownloadable.sh
# 顶部的锁说明）。
#
# df 必须带超时：事故里挂载表被几百个泄漏的 bind mount 塞满，df 会一直等，
# 而 systemd 的 1 分钟 timer 会继续拉起新的实例 —— 越等越多。

avail=$(timeout 10 df --output=avail -m / 2>/dev/null | tail -1)
case "$avail" in
  ''|*[!0-9]*)
    logger -t artex-gc "跳过：df 超时或不可读"
    exit 0
    ;;
esac

[ "$avail" -gt 3000 ] && exit 0
logger -t artex-gc "紧急清理触发，可用 ${avail}MB"
exec /usr/local/bin/gc-redownloadable.sh 1 1
