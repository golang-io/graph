package main

import (
	"database/sql"
	"encoding/json"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"gorm.io/gorm"
)

// sqlMetrics 仅安装到执行池。计时覆盖驱动、等待与 GORM 解码，不把客户端耗时误报为服务端纯锁等待。
type sqlMetrics struct {
	mu                           sync.Mutex
	lockRead, loadRuns           histogram
	queries, rows, updates, full atomic.Int64
}

func (s *sqlMetrics) install(db *gorm.DB) error {
	q := db.Callback().Query()
	// 起点由统一的查询前回调在领取放行后登记，避免依赖多个 Before 回调的注册顺序。
	return q.After("gorm:query").Register("mysqlstress:end", func(tx *gorm.DB) {
		start, ok := tx.Statement.Settings.LoadAndDelete("mysqlstress:begin")
		if !ok || tx.Error != nil {
			return
		}
		s.queries.Add(1)
		s.rows.Add(tx.RowsAffected)
		d := time.Since(start.(time.Time))
		switch tx.Statement.Dest.(type) {
		case *engine.Task:
			if _, locked := tx.Statement.Clauses["FOR"]; locked {
				s.mu.Lock()
				s.lockRead.add(d)
				s.mu.Unlock()
			}
		case *[]durable.DurableRun:
			s.full.Add(tx.RowsAffected)
			s.mu.Lock()
			s.loadRuns.add(d)
			s.mu.Unlock()
		}
	})
}

// fixedReport 不沿用在线压测的两通知和滑动窗口口径。实际完成速率只计放行至最后一次状态提交。
type fixedReport struct {
	m                  *monitor
	out                *json.Encoder
	pools              []*sql.DB
	prepare, execute   time.Duration
	verify, cleanup    time.Duration
	base               runtime.MemStats
	growth             atomic.Int64
	graphBytes, maxPkt int64
	phase              string
}

func (r *fixedReport) emit(event string, failure error) error {
	m := r.m
	w := m.fixed
	elapsed := r.execute
	if elapsed == 0 && !w.start.IsZero() {
		elapsed = time.Since(w.start)
	}
	var waits, busy, open int64
	var wait time.Duration
	for _, p := range r.pools {
		s := p.Stats()
		waits, wait = waits+s.WaitCount, wait+s.WaitDuration
		busy, open = busy+int64(s.InUse), open+int64(s.OpenConnections)
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fields := map[string]any{
		"event": event, "phase": r.phase, "time": time.Now(), "scenario": w.scenario, "graph_id": w.owner,
		"target": len(w.seen), "history": w.history, "graph_bytes": r.graphBytes, "max_allowed_packet": r.maxPkt,
		"prepare_ms": r.prepare.Milliseconds(), "execute_s": elapsed.Seconds(), "verify_ms": r.verify.Milliseconds(), "cleanup_ms": r.cleanup.Milliseconds(),
		"executions": m.calls.Load(), "verified": m.verified.Load(), "duplicates": m.duplicates.Load(), "errors": m.errors.Load(),
		"scans": m.scans.Load(), "claim_updates": m.updates.Load(), "claim_rows": m.rows.Load(),
		"query_count": w.sql.queries.Load(), "read_rows": w.sql.rows.Load(), "update_rows": w.sql.updates.Load(),
		"full_run_rows": w.sql.full.Load(), "pool_waits": waits, "pool_wait_ms": wait.Milliseconds(),
		"pool_in_use": busy, "pool_open": open, "heap_bytes": mem.HeapAlloc, "goroutines": runtime.NumGoroutine(),
		"alloc_bytes": mem.TotalAlloc - r.base.TotalAlloc, "gc": mem.NumGC - r.base.NumGC, "binlog_growth_bytes": r.growth.Load(),
	}
	m.mu.Lock()
	fields["committed"] = w.finished
	// 错误身份的调用和重复调用均不得抵消其他编号的漏执行。
	fields["missing"] = len(w.seen) - w.executed
	fields["release_to_exec_p99_ms"] = m.queue.percentile(99)
	fields["release_to_commit_p50_ms"] = m.latency.percentile(50)
	fields["release_to_commit_p99_ms"] = m.latency.percentile(99)
	if elapsed > 0 {
		fields["activity_qps"] = float64(w.finished) / elapsed.Seconds()
	}
	m.mu.Unlock()
	w.sql.mu.Lock()
	fields["task_lock_reads"] = w.sql.lockRead.n
	fields["task_lock_read_p99_ms"] = w.sql.lockRead.percentile(99)
	fields["full_run_reads"] = w.sql.loadRuns.n
	fields["full_run_read_p99_ms"] = w.sql.loadRuns.percentile(99)
	w.sql.mu.Unlock()
	if event == "final" {
		fields["ok"] = failure == nil && m.errors.Load() == 0 && m.verified.Load() == int64(len(w.seen))
		if failure != nil {
			fields["error"] = failure.Error()
		}
	}
	return r.out.Encode(fields)
}
