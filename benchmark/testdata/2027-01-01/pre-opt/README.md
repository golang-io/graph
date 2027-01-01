# durable 优化前实测 · 2027-01-01 17:07 起（UTC+8）

仅测当前工作区，不改动引擎、表结构或原始工作流。Apple M4 Pro，14 核，48 GiB，Go 1.27.3 darwin/arm64，普通构建，无 `-race`。各负载串行运行。独占临时 MySQL 9.6.0，Unix socket，InnoDB 缓冲池 128 MiB，`innodb_flush_log_at_trx_commit=1`，binlog 关闭，`max_allowed_packet=64 MiB`。部署账号按当时的建表脚本创建两张执行表，运行账号仅有业务读写权限。不代表跨机吞吐或启用 binlog 后的生产容量。

`round=0` 只预热，不参与汇总。多轮指标各列独立取第 1～3 轮中位数；P99 是三轮各自 P99 的中位数，不是合并分位数。内存按十进制 MB、GB 展示，均指累计分配而非峰值。

## 原始千节点工作流

[demo.csv](demo.csv) 记录 `demo_perf_1000.json` 默认输入，3 个独立连接池、每实例 4 worker，10 ms 轮询、30 s 租约、200 ms 恢复周期。每库先跑 immediate 串行参考，再跑 1 次预热和 3 次正式 durable。核对 `207/MID`、254 次活动调用、882 条内联记录及执行轨迹、终态和父子关系。输入和已知答案见 [cases.json](../cases.json)。

- MySQL：5.292 s，累计 4,689,443,200 B，67,678,139 次分配，533 次 GC。
- SQLite：5.902 s，累计 5,504,765,408 B，67,145,243 次分配，744 次 GC。
- 两库中位数均为 532 行含图 Task 读取、278 次全量 Run 读取、16,008 行次 Run、278 次包含 Input 的 Task 更新、145 次 Run INSERT。包含子任务，不能解读成 532 次都在读取同一张千节点主图。

计时从 `Start` 调用前到观测连接发现终态，包含原有轨迹记录和约 15 ms 间隔的轮询，不含关闭、结果比对或清理。使用进程 `runtime.MemStats` 差值，计时前主动 GC。SQL 通过引擎池 GORM 回调计数，包含调度与恢复查询，排除观测池。`graph_reads` 识别目标为 `*engine.Task` 的 `SELECT *` 或显式 Graph 投影，`input_writes` 识别更新列表中的 Input。更换 ORM 或目标类型时须复核计数器。

下面的 `-overlay` 仅在本次测试编译时加入[归档探针](demo-probe.go.txt)，不会修改测试包。使用原仓库的 Go 版本，从仓库根目录执行。MySQL 另用已建表的独占空库（`_test` 后缀），只通过环境设置 `GRAPH_EXAMPLE_MYSQL_DSN`。

```bash
overlay=../benchmark/testdata/2027-01-01/pre-opt/overlay.json
env -u GRAPH_EXAMPLE_MYSQL_DSN go -C test test -overlay="$overlay" -run '^TestMeasureBefore$' -failfast -v -count=1 -timeout=12m ./example
# 已设置 GRAPH_EXAMPLE_MYSQL_DSN 后复测 MySQL
go -C test test -overlay="$overlay" -run '^TestMeasureBefore$' -failfast -v -count=1 -timeout=12m ./example
```

## SQLite 与内核

[go-bench.csv](go-bench.csv) 为 13 组各 4 次单次采样。SQLite 端到端包含终态查询。内核两项独立计时，不访问数据库；十万分支末次 Apply 115.884 ms，99,999 条到达记录 JSON 往返 230.538 ms。未运行十万分支 MySQL 全流程，不能用最后一步推算全图。

```bash
go -C test test -run '^$' -bench '^(BenchmarkWideFork|BenchmarkEngine)$' -benchmem -benchtime=1x -count=4 ./engine/durable
GRAPH_BENCH_WIDE=1 GOMEMLIMIT=1500MiB go -C test test -run '^$' -bench '^BenchmarkWideJoin$' -benchmem -benchtime=1x -count=4 ./engine/kernel
```

## MySQL 固定规模与在线提交

数据：[逐轮汇总](mysql.csv) · [逐轮原始输出和服务端计数](mysql-raw.jsonl)。后者每行是一轮，`records` 包含程序输出的配置、阶段、执行计划、周期及最终记录。23 轮含 3 轮预热；全部通过本轮验收，各轮结束后独立确认空库。

- 百万独立 Task：同时到期 1,000,000 条，96 个 worker 消化耗时 551.732 秒（1,812.47 Task/s），逐项核验 100 万条，重复、遗漏和错误均为 0。准备 163.408 秒、核验 29.002 秒、清理 248.771 秒，进程总计 992.971 秒。单轮，不是稳态容量。P99 是对数桶上界，可能略超过实际总耗时。
- 10 万积压三轮消化耗时 57.731 / 44.454 / 50.838 秒，吞吐中位数 1,967.02 Task/s。在线 1 万条三轮完成吞吐中位数 2,498.25 Task/s，端到端 P99 中位数 71.983 ms，不能与积压口径直接比较。
- 32、128、512 分支消化耗时中位数分别为 38.87、252.84、2,428.99 ms；1,000 分支单次为 8,364.86 ms。全量读取分别为 1,056、16,512、262,656、1,001,000 行次，符合当前实现 `N × (N+1)`。1,000 分支共 1,002 次 INSERT，MySQL 行锁等待计数增加 999。
- 相同的 1 万活动加 1 万历史吞吐为 542 / 2,084 / 528 Task/s。对应的按 TaskID 读取 Run 查询在服务端累计检查约 1.98 亿 / 2 万 / 1.99 亿行，返回均约 1 万行。另一次即时 EXPLAIN 仅体现当时的计划，不足以确定历次波动的根因。保留慢轮，优化前后应同时比较扫描量。
- 百万积压无子任务。引擎结束、核验开始时，Performance Schema 记录 `redeliverCancel` 候选查询共 406 次，`SUM_ROWS_EXAMINED=403001474`，`SUM_ROWS_SENT=0`，`SUM_TIMER_WAIT` 折合 788.72 秒（多连接累计，不能直接从墙钟时间扣除）。执行中对同条件 `EXPLAIN` 观察到 `PRIMARY` 范围扫描。该开销不包含在 `full_run_rows` 中。

每轮新建同规格空执行库。编译一次后顺序执行，预热 128 分支、1,000 条在线、10,000 条积压。正式轮顺序为 32、128、512 分支、在线、带历史、10 万积压，第二轮逆序，第三轮恢复原顺序。1,000 分支和百万积压各为单次扩展测试。均无模拟业务耗时，3 实例，同一 Go 进程；`workers`、`conns`、`batch` 为每个实例的配置。固定规模运行期间不清理，先检查待执行数量，完成后逐项核验、清理并检查空库。

- `online`：12 个提交协程，窗口 512；`seconds` 和 `qps` 包含在线 Start、排空、核验、清理。`end_p99_ms` 从 Start 到终态回调。不是持续稳态吞吐。
- `backlog`、`history`、`million`：同时到期的独立任务，`history` 额外预置 1 万已完成任务。`fork*`：单 Task 经真实 Start 分叉及汇合。固定规模 `seconds` 只计统一放行至最后写回通知，`qps` 单位为活动节点/秒，`release_to_commit_p99_ms` 含排队。`wall_s` 为整个进程耗时。`alloc_bytes` 为全程增量，包含准备和校验。
- `task_lock_read_p99_ms` 包括锁等待、查询和解码，不是纯锁等待。`Com_insert`、`Com_update` 等是整个临时 MySQL 实例在每轮前后的状态增量，包含预装、核验和清理，期间使用只读查询抽查诊断计数。单 Task 宽图 `Com_insert` 包括 1 条 Task 和 N+1 条 Run。
- [load-runs-digest.csv](load-runs-digest.csv) 是每轮结束后从 `performance_schema.events_statements_summary_by_digest` 摘取的 `EXECUTE SELECT * FROM tb_graph_run WHERE TaskID=? ORDER BY RunID` 统计。高并发时摘要计数与业务条数略有差异；只用于判断扫描量，不替代逐条正确性校验。累计秒数可大于墙钟时间。

复测参数（从仓库根目录执行；大档先检查 [容量限制](../../../BASELINE.md)，本次只在隔离且关闭 binlog 的临时实例上运行）：

```bash
out=$(mktemp -d)
go -C benchmark build -o "$out/graph-measure" .
measure() { "$out/graph-measure" -instances 3 -poll 100ms -lease 30s -duration 25m -interval 15s -drain 2m "$@"; }
measure -workers 4 -conns 4 -batch 4 -scenario fork -branches 128  # 对照 32 / 512 / 1000
measure -workers 32 -conns 12 -batch 32 -scenario online -count 10000 -submitters 12 -window 512
measure -workers 4 -conns 4 -batch 4 -scenario backlog -count 10000 -history 10000
measure -workers 32 -conns 12 -batch 32 -scenario backlog -count 100000
measure -workers 32 -conns 12 -batch 32 -scenario backlog -count 1000000 -allow-large
```
