package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// fixed 对规模型验收使用硬性目标。期限、信号、无进展、命名锁丢失和日志超限均不能算作部分成功。
// 分阶段记录时间；只有引擎全部退出、逐条核验成功才允许清理本轮数据。
func (c config) fixed(parent context.Context, cfg *driver.Config, admin *gorm.DB, lock *sql.Conn,
	out *json.Encoder, owner string, initial int64) (err error) {
	deadline, stop := context.WithTimeout(parent, c.duration)
	defer stop()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(nil)
	m := newMonitor(1)
	w := newWorkset(c, owner)
	m.fixed = w
	r := &fixedReport{m: m, out: out, phase: "prepare"}
	runtime.ReadMemStats(&r.base)
	db := admin.WithContext(ctx)
	begin := time.Now()
	// 管理连接只供保护检查使用。装载和汇合都可能很长，不能只在收到完成通知时检查。
	check := func() error {
		var held bool
		if err := lock.QueryRowContext(ctx, "SELECT IS_USED_LOCK(CONCAT('graph:', LEFT(DATABASE(), 58))) = CONNECTION_ID()").Scan(&held); err != nil {
			return err
		}
		if !held {
			return errors.New("测试库独占锁丢失")
		}
		if c.binlogMiB > 0 {
			size, err := binlogBytes(lock)
			if err != nil {
				return err
			}
			r.growth.Store(max(0, size-initial))
			if r.growth.Load()>>20 >= c.binlogMiB {
				return errors.New("固定规模压测超过 binlog 预算")
			}
		}
		return nil
	}
	watch, stopWatch := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		timer := time.NewTicker(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-timer.C:
				if err := check(); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	defer func() {
		stopWatch()
		<-stopped
		if err == nil {
			err = check()
		}
		err = errors.Join(err, context.Cause(ctx))
		err = errors.Join(err, r.emit("final", err))
	}()
	if err := db.Raw("SELECT @@max_allowed_packet").Row().Scan(&r.maxPkt); err != nil {
		return err
	}
	op := enginetest.OpSpec()
	reg, err := enginetest.Registry(enginetest.FuncNode{NodeSpec: op.Spec(), Exec: func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
		return w.execute(m, op, ctx, in)
	}})
	if err != nil {
		return err
	}
	if err := w.seed(db, reg, 0, c.history, true); err != nil {
		return err
	}
	if err := w.seed(db, reg, c.history, int(c.count), false); err != nil {
		return err
	}
	err = c.withEngines(ctx, cfg, reg, m, func(engines []engine.Engine, pools []*sql.DB) error {
		r.pools = pools
		if c.scenario == "fork" {
			g := enginetest.WideFork(c.branches, c.work.Milliseconds())
			raw, err := json.Marshal(g)
			if err != nil {
				return err
			}
			r.graphBytes = int64(len(raw))
			if r.graphBytes >= r.maxPkt || (cfg.MaxAllowedPacket > 0 && len(raw) >= cfg.MaxAllowedPacket) {
				return fmt.Errorf("图快照 %d 字节超过数据库或客户端单包限制，停止提交", len(raw))
			}
			r.phase = "fork_start"
			if err := r.emit("phase", nil); err != nil {
				return err
			}
			// 不用模板伪造十万条分支，真实经历图校验、Fork 建立、任务与分支同事务落库。
			rec, err := engines[0].Start(ctx, engine.StartRequest{GraphID: owner, Graph: g})
			if err != nil {
				return err
			}
			w.parent = rec.TaskID
		}
		if err := w.ready(db); err != nil {
			return err
		}
		// 仅 EXPLAIN，不执行带锁的领取。保留有/无历史数据时优化器选择的实际索引供对比。
		var plan string
		if err := db.Raw(`EXPLAIN FORMAT=JSON SELECT RunID,TaskID,LeaseToken FROM tb_graph_run
			WHERE EngineKind=? AND Status=? AND AvailableAt<=? ORDER BY AvailableAt,RunID LIMIT ?`,
			engine.KindDurable, graph.PENDING, time.Now().UnixMilli(), c.batch).Row().Scan(&plan); err != nil {
			return err
		}
		if err := out.Encode(map[string]any{"event": "ready", "pending": len(w.seen), "task_id": w.parent,
			"claim_explain": json.RawMessage(plan), "history": c.history}); err != nil {
			return err
		}
		r.prepare, r.phase = time.Since(begin), "execute"
		return r.consume(ctx)
	})
	if err != nil {
		return err
	}
	if m.calls.Load() != int64(len(w.seen)) || m.errors.Load() != 0 || m.duplicates.Load() != 0 || w.finished != len(w.seen) {
		return errors.New("提交、调用次数或异常计数不符合预期")
	}
	r.phase = "verify"
	begin = time.Now()
	if err := w.verifyAll(db); err != nil {
		return err
	}
	r.verify = time.Since(begin)
	m.verified.Store(int64(len(w.seen)))
	r.phase = "cleanup"
	begin = time.Now()
	if err := w.cleanup(db); err != nil {
		return err
	}
	r.cleanup, r.phase = time.Since(begin), "complete"
	return nil
}

// consume 所有实例就绪后统一放行。进度取写回提交数而非开始调用数，避免线程阻塞时误判为成功。
func (r *fixedReport) consume(ctx context.Context) error {
	m, w := r.m, r.m.fixed
	tick := time.NewTicker(w.interval)
	defer tick.Stop()
	stall := time.NewTicker(min(time.Second, w.drain))
	defer stall.Stop()
	w.start = time.Now()
	last, at := 0, w.start
	close(w.gate)
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case err := <-m.failed:
			return err
		case <-w.done:
			r.execute = time.Since(w.start)
			return r.emit("phase", nil)
		case <-tick.C:
			if err := r.emit("interval", nil); err != nil {
				return err
			}
		case <-stall.C:
			m.mu.Lock()
			n := w.finished
			m.mu.Unlock()
			if n != last {
				last, at = n, time.Now()
			} else if time.Since(at) >= w.drain {
				return fmt.Errorf("连续 %s 无提交进展，完成 %d/%d", w.drain, n, len(w.seen))
			}
		}
	}
}
