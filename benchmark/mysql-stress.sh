#!/usr/bin/env bash
# 从任意目录启动 MySQL 压测。只从环境接收 DSN，日志、二进制和 PID 不写入源码目录。
set -euo pipefail
umask 077
# 在独立的 benchmark 模块内编译，外部传入的相对输出路径仍以调用目录为准。
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
mode=${1:-smoke}
if (( $# )); then shift; fi
case "$mode" in
  smoke) args=(-duration 30s -count 1000 -interval 5s) ;;
  idle)  args=(-instances 1 -submitters 0 -duration 15s -interval 5s) ;;
  # 固定规模在放行前检查待领取总数。大档默认保留保护，必须由操作者另传 -allow-large。
  backlog) args=(-scenario backlog -count 1000 -duration 5m -interval 5s) ;;
  fork) args=(-scenario fork -branches 32 -duration 5m -interval 5s -workers 4 -conns 4) ;;
  million) args=(-scenario backlog -count 1000000 -duration 2h -interval 10s -binlog-budget-mib 32768) ;;
  wide) args=(-scenario fork -branches 100000 -duration 24h -drain 10m -interval 10s -workers 4 -conns 4 -binlog-budget-mib 32768) ;;
  # 清理业务行不会清理 binlog。全天模式默认限制净增 32 GiB，开跑前应按实际磁盘空间调整。
  day)   args=(-duration 24h -interval 1m -submitters 12 -window 512 -rate 1000 -binlog-budget-mib 32768) ;;
  run)   args=() ;;
  -h|--help)
    echo "用法: bash benchmark/mysql-stress.sh {smoke|idle|day|backlog|fork|million|wide|run} [参数...]"
    echo "环境: GRAPH_TEST_MYSQL_DSN=专用空库连接串；可选 GRAPH_STRESS_DIR=新建的结果目录"
    exec go -C "$root/benchmark" run . -h ;;
  *) echo "未知模式：$mode，使用 --help 查看用法" >&2; exit 2 ;;
esac
# 离线核对规模不需要 DSN，也不生成看似已执行的结果目录。
for arg in "$@"; do
  if [[ $arg == -plan || $arg == --plan ]]; then
    exec go -C "$root/benchmark" run . "${args[@]}" "$@" -plan
  fi
done
: "${GRAPH_TEST_MYSQL_DSN:?请先设置专用空库 GRAPH_TEST_MYSQL_DSN}"
out=${GRAPH_STRESS_DIR:-"$root/.data/mysqlstress/$(date +%Y%m%d-%H%M%S)-$$"}
mkdir -p "$(dirname "$out")"
# 已有目录禁止覆盖，避免误用其他运行的 PID 和统计结果。
mkdir "$out"
out=$(cd "$out" && pwd)
go -C "$root/benchmark" build -o "$out/mysqlstress" .
echo "$$" > "$out/pid"
echo "结果目录：$out"
echo "终止：kill -TERM $$（在线模式排空；固定规模中途停止不计为通过）"
if [[ $mode == day ]]; then
  echo "全天模式请先核对 MySQL 磁盘预算。默认 binlog 净增 32 GiB 会提前停止，详见 benchmark/README.md。"
fi
# exec 保证 PID 不变。后置同名参数可覆盖预设值，例如 day -rate 0 取消速率上限。
exec "$out/mysqlstress" "${args[@]}" "$@" > "$out/metrics.jsonl" 2> "$out/error.log"
