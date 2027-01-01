# durable 分布式执行基准与验收方案

目标是发现每次执行的重复、遗漏及错误归属，随后比较相同结果下的数据库读写、锁等待、JSON 转换、分配量与耗时。所有测试使用当前工作区的引擎，不改生产代码及数据库结构。

## 1. 两个不可互相替代的基准

- **A：100 万个独立 Task。** 使用 `kernel.NewTask` 和 `Apply(Started)` 生成一个单活动节点模板，每批 500 对 Task/Run 同事务写入。每个 Task 有唯一的输入、TaskID、TicketID 和 RunID；全部到期之后才开放领取。执行前不调用 100 万次 Start，不把建库、预装、核验或删除折算成调度吞吐。在线 Start 开销另测。`-history H` 另外准备 H 对已成功的历史记录，在测量期间保留。
- **B：一个 Task、10 万个分支。** 通过一次真实 `Engine.Start`，执行 `Start → Parallel → N 个活动节点 → Merge(all) → End`。创建 N+4 个图节点、2N+2 条边，分叉根 Run 加 N 个分支 Run；首个到达的分支负责汇合，不额外创建一个汇合 Run。每个分支写不同的值，End 汇总 N 个字段。不得用 N 个 Task、Map 子任务、串行循环或直接造终态代替。

并行规模指同时可调度的 Run 数，实际执行并发不超过 `instances × workers`。压测程序在一个进程中运行多个 Engine，每个 Engine 独立连接池。真实多进程接管单独验证，不将同机结果称为跨机容量。

## 2. 环境与保护

1. 按 [README](README.md) 准备专用 MySQL 库，由部署账号仅执行 [engine/durable/mysql.sql](../engine/durable/mysql.sql) 中 `tb_graph_task` 和 `tb_graph_run` 的建表语句。压测使用 `SELECT/INSERT/UPDATE/DELETE` 账号。记录主机、Go/MySQL 版本、网络 RTT、缓冲池、连接限制、日志刷盘、binlog 类型与保留时间。不同条件不能合并为一组。
2. 先用 `-plan` 核对 `tasks/runs/activities/history_tasks/max_workers/max_connections`。`-plan` 不访问 DB，也不证明机器有足够资源。真实运行会检查空库、命名锁、连接预算和图快照单包限制。额外预留监控、复制及 DBA 连接。
3. 先跑小档，核对服务器数据盘、临时空间、undo、binlog、复制延迟和客户端 RSS。`million`、`wide` 预设 binlog 净增上限 32 GiB；需有读取 `SHOW BINARY LOGS` 的权限。检查约每 5 秒一次，净增量不是磁盘可用空间。仅在另有容量保护的独占环境才关闭此检测。超过 10 万条独立任务（含历史）或 1000 分支必须另传 `-allow-large`。
4. B 的逐条写回参考值为 `N × (N+1)`，十万分支约 **100 亿行次**。同 Task 一批可应用至多 8 份已保存结果，但每批仍会读取全部 Run，不能假定每批都能装满。先确认小档增长曲线，必要时停止升级规模。检查 `max_allowed_packet`、驱动读写超时、Go 进程内存和锁等待；图快照小于单包上限并不代表最终结果或最大 SQL 包一定可写入。
5. 固定场景的 `-duration` 是从准备至清理的总期限，`-drain` 同时限定无提交进展时间及退出等待。取消不能强行中断已在进行的内核纯计算或不可取消的事务。信号、超时、失去命名锁、超预算、错误、校验失败、缺少 final 均不得记为成功。发生失败可能留下本轮记录，保留 `graph_id` 和 `error.log`，在独占库另行排查；不自动清理旧任务。正式对照推荐每轮使用独立同规格库，删除行不会重置表空间或缓冲池。

## 3. 正确性用例

从仓库根目录执行。以下常规回归先在未设置 MySQL 环境变量的终端运行，专用集成库按下文分开配置。不要并行复用同一个测试库。

```bash
go test -race ./...
go -C test test -race ./...
go -C benchmark test -race ./...
go -C test test -race -count=3 -run 'Test(IndependentTasks|WideFork|WideJoinReplay|ContendedRequeue|LiveTakeover|StaleWorkerResultDiscarded|SavedResultAppliedAfterCrash|RuntimeCloseStopsScheduling)$' ./engine/...
```

- **C01 多提交者、多实例**：`TestIndependentTasks`，4 个提交者、2 个 Engine、64 个 Task。核对每个执行的 TaskID、独立输出和总调用数。
- **C02 重复、缺失、错投**：`TestScalePlans`、`TestBacklogIdentity`、`TestForkIdentity`。覆盖百万编号首尾、分页边界、历史 ID、串 Run、重复提交、错误尝试、分支互换和字段互换。不得仅以数量或值的总和验收。
- **C03 局部重试**：`TestWideFork`，3 实例、32 分支，指定分支首次失败，只有该分支执行两次，幂等键稳定、Attempt 递增。所有输出按分支编号对应，只有一条路径到达 End，汇合等待已清除。
- **C04 逆序、重复与取消**：`TestWideJoinReplay`，33 个活动全部派发后逆序回执；每项注入不匹配的 Attempt 及重复回执。最后一项之前不得提前结束，取消后迟到结果不得修改 Version 或产生新命令。另跑两个引擎 `TestContract` 覆盖 Merge(any)、嵌套分叉、Map、子图与调试语义。
- **C05 过期竞争**：`TestContendedRequeue`，4 个实例读到同一批 64 条过期记录，其中一条在 CAS 前保存结果。63 条各回收一次，不额外读 Task；另一条保留结果。
- **C06 退出与接管**：`TestLiveTakeover`、`TestCloseDuringClaim`、`TestRuntimeCloseStopsScheduling`、`TestStaleWorkerResultDiscarded`。确认停止领取、已接纳写入完成、未执行分支交还、旧令牌无法覆盖新结果。
- **C07 恢复边界**：`TestSavedResultAppliedAfterCrash`、`TestRecoveryPages`、`TestCorruptChildIsolation`、`TestFourthLossFailsNode`，检查已保存结果零重跑、坏数据不阻塞其他任务、修复后恢复及失联次数上限。另跑 `TestHeartbeatPoolStallCancelsOnExpiry` 验证连接池阻塞。
- **C08 MySQL 真进程**：按根目录 README 设置 `GRAPH_TEST_MYSQL_RUNTIME_DSN`，仅限 Unix、以 `_test` 结尾、已建定义表和执行表的独占库。执行 `go -C test test -race -count=3 -run '^TestMySQLProcessTakeover$' ./engine/durable`。两子进程分别收到 SIGTERM/SIGKILL，剩余进程完成存量任务。失联时允许未保存结果的节点使用原 `RunID:Seq` 重试；不能把这个故障口径套到正常吞吐测试。
- **C09 真实数据库计量及清理**：`GRAPH_BENCH_MYSQL_DSN="$GRAPH_TEST_MYSQL_DSN" go -C benchmark test -race -count=1 -run '^TestFixedMySQL$'`。仅用两张执行表，跨 500 行边界，连续执行 A、B，核验 `ready`、计量回调、全部输出及清空结果。`test/engine/durable` 里的普通 MySQL 用例另用允许测试初始化的 `_test` 库，不要给压测账号增加 DDL 权限。
- **C10 反向保护**：`bash benchmark/mysql-stress.sh wide` 未授权必须拒绝；非空库、超出连接预算或同一库第二个压测进程都应拒绝。另在一次性空库执行 `bash benchmark/mysql-stress.sh fork -branches 8 -work 500ms -duration 100ms -drain 1s`，应非零退出，不能输出 `ok=true`。失败用例最后跑。

### C11 原始样例跨引擎执行对照

`test/example/TestExampleParity` 通过 `example.FS` 读取仓库的 10 份 JSON，使用 18 组输入。每组先核对已知答案及实际可达的退出点，
再将 immediate 串行结果与 immediate 并行、durable 1 实例 × 1 worker、1 × 4、3 × 4 对照。
每个实例独立打开连接池。`demo_map_reduce` 另测 2 × 1，阻塞第一笔订单的 `calc` 直到第二笔进入，
验证两实例确实同时处理了同一父任务下的不同订单。常规运行不包含千节点图的持久化矩阵。

```bash
# 未设置 GRAPH_EXAMPLE_MYSQL_DSN 时使用临时 SQLite。
go -C test test -race -count=1 -run '^TestExampleParity$' ./example
GRAPH_EXAMPLE_FULL=1 go -C test test -v -count=1 -timeout=25m -run '^TestExampleParity$' ./example

# 单独复核 1000 节点图。可在执行前通过环境设置 GRAPH_EXAMPLE_MYSQL_DSN 切换到 MySQL。
GRAPH_EXAMPLE_FULL=1 go -C test test -v -count=1 -timeout=25m \
  -run '^TestExampleParity$/^demo_perf_1000$' ./example
```

MySQL 使用独占、库名以 `_test` 结尾、已按 [engine/durable/mysql.sql](../engine/durable/mysql.sql) 创建执行表的空库。账号仅需读写权限。
不自动建表，不写定义库。用例按唯一 TicketID 检查 Task 树和 Run，再清理本轮记录。失败可能保留记录，
应在重新运行前检查，不能和其他引擎或压力程序共用同一库。

- 比较节点的实际投影输入、参数、引用读取、出口、输出、错误和出现次数。Map 子任务按 Slot、输入和结果核对，
  允许完成顺序不同，要求最终数组有序；Controller 输入事件与派生结果分开计数，不比较调度相关的中间 State。
  不比较随机主键和时间戳，但在每轮内部核对父子归属、RunID、Seq、Attempt、领取次数、终态和残留等待。
- `demo_all_nodes` 保持原始边定义，只给 HTTP、LLM 提供固定离线响应。`demo_p1_control` 同时检查预期失败和
  `demo_child_echo` 调用。`demo_wait_wake` 等两个分支真实登记等待，再分别按 A→B 与 B→A 唤醒。
- 14 条包含活动节点的路径额外进行两种子进程接管（Unix）。`graceful` 在领取后、调用前发送 SIGTERM，
  要求回收方令牌加一、失联次数为零。`crash` 在业务计算已返回、Result 未落盘时发送 SIGKILL，允许且要求
  该次调用以原身份、输入和结果重算一次，失联次数为一；其他节点不得额外重跑。纯内联路径没有可接管租约。
- `demo_perf_1000` 默认、高分、整数及全角字符串输入分别在 `s01_red`、`s10_ser_06`、`s15_ser_06`、
  `s19_ser_06` 注入退出。每种数据库完整运行共 `18 × 5 + 14 × 2 + 1 = 119` 次根工作流，
  包含预期业务失败。此处测执行语义，不以带跟踪和进程同步的耗时评估性能。

### C12 结果合并与失联竞争

- `TestSavedResultBatch` 同步两个实例保存 10 个结果，验证两批写回及首批回滚重试，不能增加节点调用次数或多计版本。
- `TestActivityBatch` 对照逐条应用的汇合、失败和重试。`TestContract/Ownership/AnyJoin/finish` 验证自定义汇合直接结束后不会被迟到入边再次触发。
- `TestMySQLFinalLossRace` 在失联达到上限时用另一连接保存结果或续租。需配置 `GRAPH_TEST_MYSQL_DSN`，使用允许测试建表的独占 `_test` 库。

## 4. 分层压力矩阵

每组先预热，再至少 3 轮，交错执行候选配置，分别保留原始 JSONL、错误日志、退出码与执行计划。先在不启用 `-race` 的二进制上测容量，竞态检测只做正确性验收。每轮只改变一个因素。

```bash
bash benchmark/mysql-stress.sh million -plan
bash benchmark/mysql-stress.sh wide -plan

# A1：固定总连接 36、总 worker 96，观察实例数量变化
for spec in '1 96 36' '3 32 12' '6 16 6'; do
  read -r instances workers conns <<< "$spec"
  bash benchmark/mysql-stress.sh backlog -count 10000 \
    -instances "$instances" -workers "$workers" -conns "$conns" -batch 8
done

# A2：活动任务数固定，单独放大历史基数；仅在已核对资源预算后执行大档
for h in 0 10000 100000 1000000; do
  bash benchmark/mysql-stress.sh backlog -count 10000 -history "$h" \
    -duration 1h -allow-large -binlog-budget-mib 32768
done

# A3：逐步放大积压。最后两条是全量验收，按预算分开执行
bash benchmark/mysql-stress.sh backlog -count 100000 -duration 30m
bash benchmark/mysql-stress.sh million -allow-large
bash benchmark/mysql-stress.sh million -history 1000000 -allow-large

# B1：同一真实图改变宽度，不能按分支分拆成多个父任务
for n in 2 8 32 128 512 1000; do
  bash benchmark/mysql-stress.sh fork -branches "$n" -duration 30m
done
# B2：先单独核对每档，再决定是否扩大到下一档
bash benchmark/mysql-stress.sh wide -branches 10000 -allow-large
bash benchmark/mysql-stress.sh wide -allow-large
```

- **A4 连接池**：3 实例 × 32 worker，`-conns 4/8/12/24`；固定 12 连接再测 `-workers 8/32/64`、`-batch 1/8/32`。比较池等待次数及时间、领取每批有效行数、调度排队 P99 和吞吐。`backlog` 可加 `-conns 1`，`fork` 至少 2，因为放行前首个 MySQL 领取事务可能占用一条连接。
- **A5 节点耗时**：同一规模 `-work 0/10ms/100ms`；小规模另测 `-work 3s -lease 1s -count 32` 验证跨租期续租。在线 Start 吞吐、空闲扫描和长稳见 [持续压测说明](README.md)，不能将 `-window 512 -count 1000000` 当作百万同时积压。
- **B3 热行竞争**：固定 128 分支，比较 `1×1`、`1×12`、`3×4`、`3×16`；分别记录实际连接预算。`1×12` 对 `3×4` 时每池连接设为 12 和 4。对照 `-work 0/10ms`，观察并行执行是否被串行 Task 写回抵消。
- **B4 隔离内核和存储**：见下一节。若末次 Apply 快而端到端慢，结合全量读取行次、锁定查询耗时和数据库锁等待判定，不凭单项指标下结论。

## 5. 微基准与分析

```bash
go -C test test -run '^$' -bench '^BenchmarkWideFork$' -benchmem -benchtime=1x -count=3 ./engine/durable
go -C test test -run '^$' -bench '^BenchmarkWideJoin$' -benchmem -benchtime=3x -count=3 ./engine/kernel
GRAPH_BENCH_WIDE=1 go -C test test -run '^$' -bench '^BenchmarkWideJoin$/^N100000$' \
  -benchmem -benchtime=1x -count=1 ./engine/kernel
```

`BenchmarkWideFork` 使用临时 SQLite，包含 Start、完整分支执行、终态查询和输出核对。`BenchmarkWideJoin` 直接构造最后一条到达之前的内存状态，分别测 `FinalApply` 和 `ArrivalsJSON`（解码再编码）；不包含前 N-1 次写回，不证明十万分支端到端通过。`B/op` 是累计分配量，不是峰值。可在独立诊断轮加 `-cpuprofile` 和 `-memprofile`，用 `go tool pprof -top -alloc_space` 区分 JSON、图导航、汇合及 GORM 扫描。

## 6. 结果判定与回归规则

- 必须同时满足退出码 0、`ready.pending=target`、`final.ok=true`、`phase=complete`、`target=executions=committed=verified`、`duplicates=missing=errors=0`。`verified` 的单位是活动节点。A 校验两个输出来源、主键配对、终态、Attempt、租约和历史行；B 校验 N+1 条 Run、一次 End、所有 N 个字段、无剩余 Arrivals、无未应用 Result。不能只比较总数。历史记录不计入吞吐。
- `prepare_ms` 含预置、实例启动、建图、Start 和就绪检查；`execute_s` 从放行到最后一次写回通知，`activity_qps` 为已提交活动数除以此时长。`release_to_exec_p99_ms` 包含积压排队；`release_to_commit_p50_ms/p99_ms` 是活动写回分布，B 的父任务耗时要看整轮，不能将分支 P99 当成父任务 P99。`verify_ms`、`cleanup_ms` 单列。
- `committed` 按已提交的活动结果计数，不是事务数。`full_run_rows / committed` 是每个结果对应的全量 Run 读取行数；`full_run_reads` 按 `*[]durable.DurableRun` 查询计数，不含按主键复核归属。`task_lock_reads` 单列，合并后其他 worker 仍可能进入 Task 行锁。`task_lock_read_p99_ms` 包括应用等待、网络、数据库锁定读取及解码，不是纯锁等待。`query_count/read_rows/update_rows` 来自执行池 GORM 回调，不含管理池预装、核验、清理和事务控制；回滚可能计入尝试。`pool_wait_ms` 为各池累计等待。`alloc_bytes`、`gc` 是从准备期开始的进程累计增量；`heap_bytes` 是当前采样。
- `ready.claim_explain` 为候选查询的 MySQL JSON 计划。检查 `key`、估算扫描行数、排序及历史数据增长前后的变化。独占数据库另采集 `SHOW GLOBAL STATUS` 的 `Innodb_row_lock_waits`、`Innodb_row_lock_time`、`Innodb_log_waits`、`Innodb_buffer_pool_reads`、`Bytes_sent`、`Bytes_received` 前后差值，记录 CPU、RSS、磁盘与复制延迟。实例级计数包含管理查询，不当作引擎内部指标。
- 正确性错误一项即失败。性能比较先取各轮中位数并保留最小值、最大值；同环境吞吐下降超过 10%、P99 增长超过 20%、每活动分配或全量读取增长超过 10% 时追加 5 轮排查。阈值是回归复核条件，不是生产 SLA。不同宽度、不同历史基数、不同日志配置以及 `-race` 结果不得混排。

## 7. 首次校验样本（2027-01-01）

Apple M4 Pro，Go 1.27.3 darwin/arm64，临时 MySQL 9.6.0，Unix socket，缓冲池 128 MiB，`innodb_flush_log_at_trx_commit=1`，binlog 关闭。管理员执行基线 SQL；运行账号仅有专用库的 `SELECT/INSERT/UPDATE/DELETE`。以下为普通构建，`-work 0`。样本用于验证测试工具和观察增长趋势，未按生产容量验收。

- 3 实例、每池 4 连接、4 worker、批次 4，交错跑 3 轮。A 的 1 万活动 + 1 万历史各轮全部通过，消化时间 4.932 / 4.519 / 4.666 秒，吞吐中位数 2,143 活动/秒。B 的 8 / 32 / 128 分支分别完整读取 72 / 1,056 / 16,512 行次，中位消化时间 8.40 / 35.16 / 240.30 毫秒。128 分支的锁定读取 P99 三轮分别为 57.83 / 22.25 / 21.38 毫秒。
- 3 实例、每池 12 连接、32 worker、批次 32，A 的 10 万活动无历史单次冒烟全部核验成功；消化阶段 27.447 秒，3,643 活动/秒，全量 Run 读取 10 万行次。该样本不能线性推算百万档。
- 独立微基准单次测量：10 万分支 `FinalApply` 约 138 ms，累计分配 84.6 MB；99,999 项 `ArrivalsJSON` 原文 6,088,834 字节，往返约 257 ms，累计分配 179.9 MB。它们是独立的内存工作，不是各分支平均成本，也不是 MySQL 完整工作流耗时。
- 8 分支、每个节点模拟耗时 500 ms、总期限 100 ms，按预期非零退出、`ok=false`。百万独立任务和十万分支的完整 MySQL 验收尚未执行。
