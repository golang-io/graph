# graph · 跨引擎正确性验收与 durable 压测

## 先验证执行结果，再比较性能

2027-01-01 使用 [example/](../example/) 的 **10 份原始 JSON、18 组输入**，SQLite 和 MySQL 9.6.0 各完成
119 次根工作流，合计 **238 次全部符合预期**。其中 `demo_p1_control/failure` 应为 `FAILED`，
而 `demo_all_nodes/local` 的输出虽含 `FAIL`，工作流状态应为 `SUCCEEDED`。不能只统计成功状态数。
MySQL 使用仅有 `SELECT/INSERT/UPDATE/DELETE` 权限的账号，结束后 Task 和 Run 均剩 0 行。

### 回归数据归档

- [执行代码精简和索引对照（2027-01-01）](testdata/2027-01-01/simplify/README.md)：238 次原图对照、单项索引复测、父子等待与租约扫描执行计划、旧库升级和回退验证。区分单项索引效果与最终组合的性能。
- [同 Task 结果合并与故障恢复复测（2027-01-01）](testdata/2027-01-01/result-batch/README.md)：238 次原图验收、两实例同步写回与事务回滚、MySQL 交替压测。1,000 分支耗时中位数从 5.742 秒降至 1.608 秒，全量 Run 读取从 1,000 次降至 179 次。未重测百万独立 Task 或十万分支全流程。
- [数据库访问与快照复用优化后复测（2027-01-01）](testdata/2027-01-01/post-opt/README.md)：原图 238 次验收、百万独立 Task 逐项核验、宽分支及小规模回退复核。百万积压消化耗时 505.378 秒；[前后逐项比较](testdata/2027-01-01/post-opt/comparison.csv)保留各场景样本数。
- [优化前性能基线（2027-01-01 17:07）](testdata/2027-01-01/pre-opt/README.md)：千节点原图、在线提交、独立积压和宽分支的复测口径与逐轮数据。百万独立 Task 单轮已全部核验，消化耗时 551.732 秒。十万分支仅测末次汇合及 JSON 往返。
- [cases.json](testdata/2027-01-01/cases.json)：18 组输入、唤醒顺序、故障点、已知预期字段或错误。
  `serial_output` / `serial_error` 是归档时重新执行 immediate 串行模式取得的完整参考结果，不是手写预期。
  `graph_sha256` 记录原图文件的 SHA-256，路径相对仓库根目录。原图变化时应重新确认预期。
- [executions.csv](testdata/2027-01-01/executions.csv)：两次完整验收的 238 条逐次记录。按 `graph_id + case`
  关联输入，按 `database + mode` 比较。`activities` 为纳入对照的活动调用数，`inline_records` 为内联记录数
  （Controller 的事件和结果分别计数），都不是图定义中的节点数。`replay=true` 时另有一次被中断的未落盘计算，
  已单独核对身份和输入输出。`subtest_seconds` 来自 Go 测试日志；串行基准没有独立计时，留空。耗时含测试开销。
- [mysql-scale.csv](testdata/2027-01-01/mysql-scale.csv)：13 条正常规模样本和 1 条预期超时样本。
  统计吞吐时只取 `ok=true`，按场景、规模和配置分组。10 万独立 Task 单轮消化耗时 27.447 秒，约 3,643 Task/s。
- [go-bench.csv](testdata/2027-01-01/go-bench.csv)：SQLite 完整分支工作流和内核微基准，共 17 条。
  `bytes_per_op` 是累计分配量，不是峰值。10 万分支末次 `FinalApply` 约 138 ms，`ArrivalsJSON` 往返约 257 ms，
  **不包含前 99,999 次写回**。该文件是早期样本，不能与后续复测合并计算中位数。

这些文件是按日期保存的快照，不是运行时配置。当前用例以 [parity_test.go](../test/example/parity_test.go)
和原图为准。后续结果另存日期目录，保留旧基准；不要保存连接串、账号口令、数据库文件或未筛选的终端输出。

### 如何复跑

从仓库根目录执行。默认使用临时 SQLite；常规竞态测试不包括耗时较长的千节点持久化矩阵。

```bash
# 常规正确性检查
env -u GRAPH_EXAMPLE_MYSQL_DSN -u GRAPH_EXAMPLE_FULL \
  go -C test test -race -count=1 -run '^TestExampleParity$' ./example

# 完整 SQLite 验收，含千节点图的四组输入
env -u GRAPH_EXAMPLE_MYSQL_DSN GRAPH_EXAMPLE_FULL=1 \
  go -C test test -v -failfast -count=1 -timeout=25m -run '^TestExampleParity$' ./example

# 完整 MySQL 验收：先按下文说明准备独占的 *_test 库，交互输入 DSN
read -rs GRAPH_EXAMPLE_MYSQL_DSN
GRAPH_EXAMPLE_MYSQL_DSN="$GRAPH_EXAMPLE_MYSQL_DSN" GRAPH_EXAMPLE_FULL=1 \
  go -C test test -v -failfast -count=1 -timeout=25m -run '^TestExampleParity$' ./example
unset GRAPH_EXAMPLE_MYSQL_DSN
```

MySQL 对照测试只接受 **`_test` 结尾**、已按 [engine/durable/mysql.sql](../engine/durable/mysql.sql) 创建执行表
的专用空执行库，使用 `GRAPH_EXAMPLE_MYSQL_DSN`，与下方压力工具的 `GRAPH_TEST_MYSQL_DSN` 不同。
仅复测千节点图时，将完整命令的 `-run` 改为 `'^TestExampleParity$/^demo_perf_1000$'`。完整验收需要 Unix 信号支持。

### 通过的判据

每种数据库各 `18 × 5 + 14 × 2 + 1 = 119` 次。每组先校验已知答案，再与串行基准比较节点输入、参数、引用读取、
输出、出口、错误、调用次数，以及终态 Task、Run 和父子关系。Map 允许子任务完成顺序不同，最终数组顺序必须一致。

- `serial` / `parallel`：immediate 串行与并行；`single` / `pool` / `cluster`：durable 分别为 1×1、1×4、3×4（实例×worker）。
  订单样例另跑 `split`（2×1），要求两笔订单的 `calc` 同时处于执行中。HTTP 和 LLM 使用固定离线响应。
- 有活动节点的 14 组输入额外测试 `graceful`（领取后、调用前 SIGTERM）和 `crash`（计算后、结果落盘前 SIGKILL）。
  两者均要求新令牌加一，失联次数分别为 0、1。强制退出只允许被中断的调用按原 `RunID:Seq` 重算一次，
  不代表外部副作用只发生一次。纯内联路径没有可交接的租约。
- `demo_perf_1000` 每库 28 次。默认输入 `207/MID`，高分输入 `291/HIGH`，整数输入 `207/MID`，
  全角字符串输入 `587/MID`；对应退出点为 `s01_red`、`s10_ser_06`、`s15_ser_06`、`s19_ser_06`。
  这四组分别有 254、242、254、284 次纳入对照的活动调用。测试日志中的 `PASS` 需结合实际运行范围判读，不能把跳过算作通过。

## MySQL 性能测试入口

**[完整用例、分级压测方案与验收标准](BASELINE.md)**。三种负载不能混用吞吐口径：

- `backlog` / `million`：预装独立 Task，全量到期后开放领取，计量消化积压的速度。
- `fork` / `wide`：真实 `Engine.Start` 创建一个 Task，N 个活动分支经过 `Merge(all)` 汇合，逐字段核验。
- `smoke` / `idle` / `day` / `run`：在线模式，每个流程执行一个活动节点，采用在途窗口、持续核验和清理。下文第 2、3 节专指在线模式。

默认节点立即返回；`-work 100ms` 可模拟等待外部服务。一个 Go 进程创建多个 Engine，各自拥有独立连接池，共享一套 MySQL 表。没有 HTTP、跨主机通信或真实下游调用。

`benchmark/` 是独立 Go 模块，通过本地 `replace` 使用当前工作区的引擎和 `test/engine/enginetest` 测试节点。未设置 `GRAPH_BENCH_MYSQL_DSN` 时，`go -C benchmark test -race ./...` 不访问数据库。

```bash
# 不连库、不装载，只输出两种目标规模、worker 和连接预算
bash benchmark/mysql-stress.sh million -plan
bash benchmark/mysql-stress.sh wide -plan
```

## 1. 先准备专用库

使用 Go 1.27 和 MySQL 8+ InnoDB。先由管理员创建独占的空库，例如 `graph_stress`，只执行 [engine/durable/mysql.sql](../engine/durable/mysql.sql) 中 `tb_graph_task` 和 `tb_graph_run` 的建表语句，不创建定义表。再给压测账号授予该库的读写权限。不要使用业务库，也不要与其他引擎、契约测试共用。压测启动不执行 DDL。

在仓库根目录执行以下命令（Bash 和 zsh 均可）。交互输入 DSN，避免口令出现在命令历史里。格式示例：`user:password@tcp(host:3306)/graph_stress?charset=utf8mb4&parseTime=true&timeout=3s`。远程连接按数据库要求配置 TLS。

```bash
read -rs GRAPH_TEST_MYSQL_DSN
export GRAPH_TEST_MYSQL_DSN
./benchmark/mysql-stress.sh backlog -count 1000 -history 1000
./benchmark/mysql-stress.sh fork -branches 32
./benchmark/mysql-stress.sh smoke
./benchmark/mysql-stress.sh idle -poll 20ms
./benchmark/mysql-stress.sh --help
```

仅接受 `_test` 或 `_stress` 结尾的库名。库中只允许空的 `tb_graph_task`、`tb_graph_run`。进程独占 MySQL 命名锁；同一工具的第二个进程会被拒绝。该锁不能阻止其他应用写入。

## 2. 短测、限流和全天运行

```bash
# 真实提交，连续 5 分钟；不限制每秒提交数，但最多 512 个未校验任务。
./benchmark/mysql-stress.sh run -duration 5m -instances 3 -workers 32 \
  -conns 12 -batch 32 -submitters 12 -window 512 -interval 10s

# 模拟 100ms 节点：全局目标 500 次提交/秒，先验证连接和任务积压情况。
./benchmark/mysql-stress.sh run -duration 2m -work 100ms -rate 500 \
  -instances 3 -workers 64 -conns 12 -window 1024 -interval 10s

# 盘点 binlog 容量：先采集一个完整样本，查看 final.binlog_growth_bytes。
./benchmark/mysql-stress.sh run -count 10000 -duration 2m -binlog-budget-mib 1024
```

`day` 指定 **24 小时提交期**、每分钟一次指标、3 个 Engine、每实例 32 worker / 12 连接 / 批次 32、全局 12 个提交方、窗口 512、每秒最多 1,000 次提交、32 GiB binlog 净增长保护。命令行后置参数覆盖预设。`-rate 0` 表示不限制速率；`-count` 与 `-duration` 任一先到即停止提交。`-submitters 0` 只测空闲扫描。`-workers`、`-conns`、`-batch` 是每实例参数；`-submitters`、`-window`、`-rate` 是整个进程的参数。连接峰值预算为 `instances × conns + 2`，还要给 MySQL 其他会话留出空间。

**先核查数据盘、binlog、备份和复制空间。** 1,000 条/秒持续 24 小时最多提交 8,640 万条。按 `样本 binlog 净增长字节 / verified × 目标速率 × 86400` 估算，再留出余量。清理终态行不会删除 binlog。启用保护时每约 5 秒读取实例级 `SHOW BINARY LOGS`，需相应权限；增长达到阈值会提前结束，不能算作跑满一天。统计的是整个实例净增量，受日志过期、其他写入影响，不是文件系统剩余空间保障。禁用 binlog 的独占实例不产生这部分日志。`-binlog-budget-mib 0` 关闭本工具的监测，只应在另有可靠的容量监控时使用。脚本不修改服务器参数或清理 MySQL 日志。

```bash
# 将 OUT 设置为尚不存在的目录；建议使用独立的压测主机，避免机器休眠。
OUT="$PWD/.data/mysqlstress/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$(dirname "$OUT")"
GRAPH_STRESS_DIR="$OUT" nohup ./benchmark/mysql-stress.sh day \
  -instances 3 -workers 32 -conns 12 -batch 32 -submitters 12 \
  -window 512 -rate 1000 -interval 1m >"$OUT.launch.log" 2>&1 &
echo "PID=$! OUT=$OUT"
```

上例保留 32 GiB 保护。**按照[本机实测](../test/reports/mysql-performance-20270101.md)，若开启 ROW/FULL 且期间没有日志过期，1,000 条/秒下预计约 1.6 小时就会触发保护。** 例如只有 32 GiB 日志预算时先用 `-rate 50` 校准；确需 1,000 条/秒持续一天时，先确认拥有足够的独立磁盘空间与保留策略，再按实际预算调整 `-binlog-budget-mib`。速率是上限，不保证达到该值。

脚本会编译当前工作区，输出到私有目录，`exec` 后 PID 不变。未设置 `GRAPH_STRESS_DIR` 时默认输出到仓库下 `.data/mysqlstress/<时间>-<PID>/`，不进入 Git。

```bash
# 确认启动成功，观察进度。手动停止前请核对 PID 与实际进程。
cat "$OUT.launch.log"
tail -f "$OUT/metrics.jsonl"
cat "$OUT/error.log"
ps -p "$(cat "$OUT/pid")" -o pid,command
kill -TERM "$(cat "$OUT/pid")"
```

`SIGTERM` / `Ctrl+C` 停止新提交并等待在途任务，`-drain` 默认 2 分钟。若数据库错误、任务重复、租约回收、输出校验失败或无进展，程序非零退出。异常退出后可能留下记录；先按首行 `graph_id` 排查，不要盲目清库。仅自动清理本轮已收到回执、成功且校验通过的 Task 与 Run，按批次事务删除，影响行数不符时回滚。无 `final` 记录视为未完成。

## 3. 判读结果

`metrics.jsonl` 每行一个 JSON 对象，包含 `config`、`interval` 和 `final`。以退出码、`final.ok`、`stop_reason` 和数量共同判定。完整全天验收要求退出码 0、`ok=true`、`stop_reason=duration`、运行不少于 86,400 秒、`submitted=executions=verified>0` 且 `errors=duplicates=inflight=0`。收到人工信号即使清理成功也是 `signal`，达到日志预算是 `binlog_budget`。

- `start_qps`：成功提交回执数/秒；`verified_qps`：完成终态核验及清理的流程数/秒。`interval` 是本时段，`final` 包含停止后的等待及清理。
- `scan_qps`：所有 Engine 候选 SELECT 合计，既不是全库 SQL QPS，也不是流程吞吐上限。`claim_updates` 是领取 UPDATE 次数，`claim_rows` 是提交前驱动报告的影响行数，不作为成功判据。
- `start_p99_ms`：调用 Start 到收到回执；`start_to_exec_p99_ms`：调用 Start 到业务节点开始；`end_p50_ms`、`end_p95_ms`、`end_p99_ms`：调用 Start 至第二次状态通知。均为累计近似分位数，使用固定对数桶上界，不包含后续校验清理。`recent_end_p99_ms` 只统计本周期完成的任务，没有新样本时省略。该口径仅适用于此工具的单活动节点图。
- `inflight` 包括正在提交、执行或等待批量校验的记录，不等于数据库 `RUNNING` 数。`pool_in_use`、`pool_open` 为执行池采样；`pool_waits`、`pool_wait_ms` 为连接池累计等待次数和毫秒数。`heap_bytes`、`gc`、`goroutines` 用于排查长期增长。受监测且开启 binlog 时，`binlog_growth_bytes` 为最近检查到的净增量。
- 需要单独观察 MySQL 的磁盘、CPU、事务等待、慢查询和复制延迟。窗口限制可以控制在途记录和进程内跟踪表的规模，不能限制累计日志和数据库表空间的物理大小。
