// Command mysqlstress 使用独立连接池运行多个 durable 实例，支持在线提交、预装积压和单任务宽分支。
// 仅允许独占的空测试库。连接串只读环境变量，避免凭据进入命令行和结果文件。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// config 中并发参数按实例计算，提交并发、速率及在途上限则是整个进程共享的预算。
type config struct {
	scenario                                                   string
	branches, history                                          int
	plan, large                                                bool
	instances, workers, conns, batch, submitters, window, rate int
	count, binlogMiB                                           int64
	duration, interval, poll, lease, work, drain               time.Duration
}

func main() {
	var c config
	flag.StringVar(&c.scenario, "scenario", "online", "online 持续提交；backlog 同时到期的独立任务；fork 单 Task 并行汇合")
	flag.IntVar(&c.branches, "branches", 0, "fork 的真实活动分支数，2 至 100000")
	flag.IntVar(&c.history, "history", 0, "固定规模场景额外预置的已成功 Task 数量，最多 10000000")
	flag.BoolVar(&c.plan, "plan", false, "仅输出固定规模、理论读放大和连接预算，不访问数据库")
	flag.BoolVar(&c.large, "allow-large", false, "明确允许装载超过 10 万条任务或超过 1000 条汇合分支")
	flag.IntVar(&c.instances, "instances", 3, "同一进程内的 Engine 实例数")
	flag.IntVar(&c.workers, "workers", 32, "每实例的执行额度")
	flag.IntVar(&c.conns, "conns", 12, "每实例最大连接数，此外预留 2 个管理连接")
	flag.IntVar(&c.batch, "batch", 32, "每批领取上限，不超过 workers")
	flag.IntVar(&c.submitters, "submitters", 36, "全局并发 Start 数，0 仅测空闲")
	flag.IntVar(&c.window, "window", 4096, "从开始提交到完成校验清理的在途任务上限")
	flag.IntVar(&c.rate, "rate", 0, "全局每秒提交上限，0 不限速")
	flag.Int64Var(&c.count, "count", 0, "在线累计提交上限（0 不限）；backlog 必填，为同时到期的任务数")
	flag.Int64Var(&c.binlogMiB, "binlog-budget-mib", 0, "MySQL 实例 binlog 净增长保护阈值（MiB），0 不监测")
	flag.DurationVar(&c.duration, "duration", 30*time.Second, "在线提交时长；固定规模为含装载和核验的总期限")
	flag.DurationVar(&c.interval, "interval", 10*time.Second, "JSONL 指标输出间隔")
	flag.DurationVar(&c.poll, "poll", 100*time.Millisecond, "空闲轮询间隔")
	flag.DurationVar(&c.lease, "lease", 30*time.Second, "执行租约")
	flag.DurationVar(&c.work, "work", 0, "每个活动节点模拟耗时，如 100ms")
	flag.DurationVar(&c.drain, "drain", 2*time.Minute, "无进展、停止提交后等待完成的超时")
	flag.Parse()
	if err := run(c, json.NewEncoder(os.Stdout)); err != nil {
		fmt.Fprintln(os.Stderr, "mysqlstress:", err)
		os.Exit(1)
	}
}

// parseDSN 同时支持驱动格式与带 mysql:// 前缀的驱动格式；不回显解析错误中的原始连接串。
func parseDSN(raw string) (*driver.Config, error) {
	cfg, err := driver.ParseDSN(strings.TrimPrefix(raw, "mysql://"))
	if err != nil || !regexp.MustCompile(`^[a-zA-Z0-9_]+_(test|stress)$`).MatchString(cfg.DBName) {
		return nil, errors.New("请设置 GRAPH_TEST_MYSQL_DSN，数据库名必须以 _test 或 _stress 结尾")
	}
	cfg.ParseTime = true
	if cfg.Timeout == 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	return cfg, nil
}

// guard 在引擎自动回收之前验证专用测试库。命名锁由专用物理连接持有，
// 防止两次压测同时通过空库检查，运行期间还会定期核对该连接仍持锁。
func guard(ctx context.Context, conn *sql.Conn, name string, budget int) (string, error) {
	var db, version string
	var limit, locked int
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE(), VERSION(), @@max_connections, GET_LOCK(CONCAT('graph:', LEFT(DATABASE(), 58)), 0)").Scan(&db, &version, &limit, &locked); err != nil {
		return "", err
	}
	if db != name || locked != 1 {
		return "", errors.New("数据库不匹配或已有压测进程持锁")
	}
	if budget+2 >= limit {
		return "", fmt.Errorf("请求 %d 个连接，MySQL max_connections=%d，请降低连接预算", budget+2, limit)
	}
	rows, err := conn.QueryContext(ctx, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()")
	if err != nil {
		return "", err
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			rows.Close()
			return "", err
		}
		tables = append(tables, table)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(tables) != 2 {
		return "", errors.New("压测库仅允许 engine/durable/mysql.sql 中的两张空执行表 tb_graph_task 和 tb_graph_run")
	}
	for _, table := range tables {
		if table != "tb_graph_run" && table != "tb_graph_task" {
			return "", errors.New("拒绝使用含其他表的库，请使用空的独占测试库")
		}
		var present int
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+")").Scan(&present); err != nil {
			return "", err
		}
		if present != 0 {
			return "", fmt.Errorf("%s 非空，拒绝自动回收或删除已有数据", table)
		}
	}
	return version, nil
}

// binlogBytes 读取服务器保留的二进制日志总大小。仅启用预算时调用，不修改日志策略。
// 不同 MySQL 版本在文件名和大小之后可能还有 Encrypted 等列。
func binlogBytes(conn *sql.Conn) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var enabled bool
	if err := conn.QueryRowContext(ctx, "SELECT @@log_bin").Scan(&enabled); err != nil || !enabled {
		return 0, err
	}
	rows, err := conn.QueryContext(ctx, "SHOW BINARY LOGS")
	if err != nil {
		return 0, fmt.Errorf("无法读取二进制日志大小，请确认测试账号权限: %w", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil || len(columns) < 2 {
		return 0, errors.New("无法识别 SHOW BINARY LOGS 的返回格式")
	}
	var total, size int64
	fields := make([]any, len(columns))
	for i := range fields {
		fields[i] = new(sql.RawBytes)
	}
	fields[1] = &size
	for rows.Next() {
		if err := rows.Scan(fields...); err != nil {
			return 0, err
		}
		total += size
	}
	return total, rows.Err()
}

// verify 按回执中的主键、唯一 GraphID、终态、输出及令牌一起限定删除范围。
// 每条验证应当恰好匹配一条 Task 和一条 Run；不满足时整批回滚，保留异常数据供核查。
// 仅清理事务使用 READ COMMITTED，避免多表删除在 RR 下对相邻记录加间隙锁干扰业务写入。
func verify(db *gorm.DB, owner string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`DELETE r, t FROM tb_graph_task t JOIN tb_graph_run r ON r.TaskID=t.TaskID
			WHERE t.GraphID=? AND t.TaskID IN ? AND t.EngineKind=? AND r.EngineKind=?
			AND t.Status=? AND r.Status=? AND r.LeaseToken=1 AND r.LostCount=0
			AND r.LeaseUntil=0 AND r.Result IS NULL AND JSON_UNQUOTE(JSON_EXTRACT(t.Output,'$.v'))='ok'`,
			owner, ids, engine.KindDurable, engine.KindDurable, graph.SUCCEEDED, graph.SUCCEEDED)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(2*len(ids)) {
			return fmt.Errorf("校验失败，预期 %d 行，实际 %d 行，本批回滚", 2*len(ids), res.RowsAffected)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// run 将管理连接与各 Engine 的业务连接池隔离，避免校验操作占满节点执行使用的连接。
func run(c config, output *json.Encoder) (err error) {
	if c.instances < 1 || c.instances > 256 || c.conns < 1 || c.conns > 10000 || c.workers < 1 || c.workers > 65536 || c.batch < 1 ||
		c.submitters < 0 || c.submitters > 65536 || c.window < 1 || c.window > 1000000 || c.count < 0 || c.rate < 0 || c.rate > 1000000 || c.binlogMiB < 0 ||
		c.duration <= 0 || c.interval <= 0 || c.poll <= 0 || c.lease < time.Millisecond || c.work < 0 || c.work%time.Millisecond != 0 || c.drain <= 0 || flag.NArg() != 0 {
		return errors.New("压测参数越界，请检查 -h；work 必须是整毫秒")
	}
	// 与 durable.Options 保持相同的批次约束，配置记录输出实际生效的值。
	c.batch = min(c.workers, c.batch)
	if err := c.checkScenario(); err != nil {
		return err
	}
	if c.plan {
		return output.Encode(c.planFields())
	}
	cfg, err := parseDSN(os.Getenv("GRAPH_TEST_MYSQL_DSN"))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	admin, err := gorm.Open(mysql.Open(cfg.FormatDSN()), engine.GormConfig())
	if err != nil {
		return err
	}
	pool, err := admin.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.SetMaxOpenConns(2)
	lock, err := pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	version, err := guard(ctx, lock, cfg.DBName, c.instances*c.conns)
	if err != nil {
		return err
	}
	var initialBinlog int64
	if c.binlogMiB > 0 {
		if initialBinlog, err = binlogBytes(lock); err != nil {
			return err
		}
	}
	id := "stress-" + kernel.NewID()
	if err := output.Encode(map[string]any{
		"event": "config", "time": time.Now(), "graph_id": id, "mysql": version, "instances": c.instances,
		"scenario": c.scenario, "branches": c.branches, "history": c.history,
		"workers": c.workers, "conns": c.conns, "batch": c.batch, "poll": c.poll.String(), "lease": c.lease.String(),
		"submitters": c.submitters, "window": c.window, "rate": c.rate, "work": c.work.String(), "duration": c.duration.String(),
		"count": c.count, "interval": c.interval.String(), "drain": c.drain.String(), "binlog_budget_mib": c.binlogMiB,
	}); err != nil {
		return err
	}
	if c.scenario != "online" {
		return c.fixed(ctx, cfg, admin, lock, output, id, initialBinlog)
	}
	m := newMonitor(c.window)
	op := enginetest.OpSpec()
	reg, err := enginetest.Registry(enginetest.FuncNode{NodeSpec: op.Spec(), Exec: func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
		m.executing(in.Key.TaskID)
		return op.Execute(ctx, in)
	}})
	if err != nil {
		return err
	}
	g := enginetest.G([]graph.Node{
		enginetest.N("work", enginetest.OpType, enginetest.OpInput{Set: map[string]any{"v": "ok"}, SleepMS: c.work.Milliseconds()}),
		enginetest.In(enginetest.N("finish", builtin.End, nil), map[string]graph.InputRef{"v": enginetest.R("work", "v")}),
	}, enginetest.E("work", "finish"))
	return c.withEngines(ctx, cfg, reg, m, func(engines []engine.Engine, pools []*sql.DB) error {
		stats := newReport(m, pools, output)
		stats.binlogStart = initialBinlog
		return c.drive(ctx, engines, admin, lock, stats, engine.StartRequest{GraphID: id, Graph: g})
	})
}

// withEngines 让三种负载复用相同的实例、连接池和关闭路径，管理连接不参与调度。
func (c config) withEngines(ctx context.Context, cfg *driver.Config, reg *node.Registry, m *monitor,
	drive func([]engine.Engine, []*sql.DB) error) (err error) {
	var engines []engine.Engine
	var pools []*sql.DB
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), c.drain)
		defer cancel()
		// 固定规模验收失败时停止所有实例，避免边关闭边继续消费未核验的数据。
		for _, e := range engines {
			e.(*durable.Engine).StopScheduling()
		}
		for _, e := range engines {
			err = errors.Join(err, e.Close(closeCtx))
		}
		for _, p := range pools {
			err = errors.Join(err, p.Close())
		}
	}()
	for range c.instances {
		db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), engine.GormConfig())
		if err != nil {
			return err
		}
		p, err := db.DB()
		if err != nil {
			return err
		}
		pools = append(pools, p)
		p.SetMaxOpenConns(c.conns)
		p.SetMaxIdleConns(c.conns)
		if err = m.instrument(db); err != nil {
			return err
		}
		e, err := durable.With(durable.Options{Workers: c.workers, ClaimBatchSize: c.batch, PollInterval: c.poll, LeaseDuration: c.lease})(ctx, engine.EngineConfig{DB: db, Nodes: reg, Observer: m})
		if err != nil {
			return err
		}
		engines = append(engines, e)
	}
	return drive(engines, pools)
}

var errBinlogBudget = errors.New("binlog 净增长达到预算，已停止提交并完成在途校验")

// drive 采用有界在途窗口：所有任务经 Start 提交，只有终态校验并清理后才归还窗口。
// 到期或收到 SIGTERM 后停止投递，允许已开始的 Start 返回并限时等待剩余任务完成。
func (c config) drive(parent context.Context, engines []engine.Engine, admin *gorm.DB, lock *sql.Conn, stats *report, req engine.StartRequest) (err error) {
	ctx, cancel := context.WithTimeout(parent, c.duration)
	defer cancel()
	m := stats.m
	slots := make(chan struct{}, c.window)
	var seq atomic.Int64
	var pace <-chan time.Time
	if c.rate > 0 {
		ticker := time.NewTicker(time.Second / time.Duration(c.rate))
		defer ticker.Stop()
		pace = ticker.C
	}
	var producers sync.WaitGroup
	for i := range c.submitters {
		producers.Go(func() {
			for ctx.Err() == nil {
				if c.count > 0 && seq.Add(1) > c.count {
					return
				}
				if pace != nil {
					select {
					case <-ctx.Done():
						return
					case <-pace:
					}
				}
				select {
				case <-ctx.Done():
					return
				case slots <- struct{}{}:
				}
				if ctx.Err() != nil {
					<-slots
					return
				}
				call, stop := context.WithTimeout(context.Background(), 30*time.Second)
				begin := time.Now()
				rec, err := engines[i%len(engines)].Start(call, req)
				stop()
				if err != nil {
					m.EngineError(fmt.Errorf("Start: %w", err))
					return
				}
				m.accepted(rec.TaskID, begin)
			}
		})
	}
	// 完成通知为有界、非阻塞发送，异常退出时也可安全等待提交协程。
	stopped := make(chan struct{})
	go func() {
		if c.submitters == 0 {
			<-ctx.Done()
		}
		producers.Wait()
		close(stopped)
	}()
	defer func() {
		// 提前收到信号时，即便全部清理成功也不能把该轮算作完成了目标时长。
		switch {
		case errors.Is(err, errBinlogBudget):
			stats.reason = "binlog_budget"
		case err != nil:
			stats.reason = "error"
		case parent.Err() != nil:
			stats.reason = "signal"
		case c.count > 0 && m.submitted.Load() == c.count:
			stats.reason = "count"
		default:
			stats.reason = "duration"
		}
		cancel()
		producers.Wait()
		err = errors.Join(err, stats.emit("final", len(slots), err))
	}()
	report := time.NewTicker(c.interval)
	defer report.Stop()
	flush := time.NewTicker(200 * time.Millisecond)
	defer flush.Stop()
	batch := make([]string, 0, min(256, max(1, c.window/2)))
	last := time.Now()
	var deadline <-chan time.Time
	var overBudget bool
	for {
		select {
		case err := <-m.failed:
			return err
		case <-stopped:
			stopped = nil
			deadline = time.After(c.drain)
		case <-deadline:
			return errors.New("停止提交后仍有未校验任务，等待超时")
		case <-report.C:
			if err := stats.emit("interval", len(slots), nil); err != nil {
				return err
			}
		case id := <-m.completed:
			batch = append(batch, id)
			if len(batch) < cap(batch) {
				continue
			}
		case <-flush.C:
			if len(slots) == 0 {
				last = time.Now()
			}
			if time.Since(last) > c.drain {
				return errors.New("在途任务长期没有完成，停止施压")
			}
		}
		if len(batch) > 0 {
			if err := verify(admin, req.GraphID, batch); err != nil {
				return err
			}
			m.forget(batch)
			for range batch {
				<-slots
			}
			batch = batch[:0]
			last = time.Now()
		}
		// 命名锁所用连接不允许被静默替换；发生断线时立即停止。
		if time.Since(stats.checked) >= 5*time.Second || (stopped == nil && len(slots) == 0) {
			var owned int
			if err := lock.QueryRowContext(context.Background(), "SELECT IS_USED_LOCK(CONCAT('graph:', LEFT(DATABASE(), 58))) = CONNECTION_ID()").Scan(&owned); err != nil || owned != 1 {
				return errors.New("失去测试库独占锁")
			}
			if c.binlogMiB > 0 {
				size, err := binlogBytes(lock)
				if err != nil {
					return err
				}
				stats.binlogGrowth = max(0, size-stats.binlogStart)
				// 达到保护阈值时只停止新增请求，允许在途任务完成清理，实际用量可能略超预算。
				if stats.binlogGrowth>>20 >= c.binlogMiB {
					overBudget = true
					cancel()
				}
			}
			stats.checked = time.Now()
		}
		if stopped == nil && len(slots) == 0 {
			if m.errors.Load() != 0 || m.verified.Load() != m.submitted.Load() || m.verified.Load() != m.calls.Load() {
				return errors.New("执行、提交、校验数量或错误数不符合预期")
			}
			// 空库是启动前提；排空后再独立检查一次，防止只依据进程内计数判断成功。
			var remains bool
			if err := admin.Raw(`SELECT EXISTS(SELECT 1 FROM tb_graph_task) OR EXISTS(SELECT 1 FROM tb_graph_run)`).Row().Scan(&remains); err != nil {
				return err
			}
			if remains {
				return errors.New("压测结束后测试库仍有任务记录，请核查本轮 graph_id")
			}
			if overBudget {
				return errBinlogBudget
			}
			return nil
		}
	}
}
