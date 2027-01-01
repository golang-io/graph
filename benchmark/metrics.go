package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-io/graph"
	"gorm.io/gorm"
)

// histogram 以微秒为起点，使用 1.01 倍的对数桶。记录每个桶的上界，
// 占用固定内存，运行一天也不保留已经完成的任务样本。
type histogram struct {
	buckets [3072]int64
	n       int64
}

func (h *histogram) add(d time.Duration) {
	us := max(1, math.Ceil(float64(d)/float64(time.Microsecond)))
	index := int(math.Ceil(math.Log(us) / math.Log(1.01)))
	h.buckets[min(index, len(h.buckets)-1)]++
	h.n++
}

func (h *histogram) percentile(p int64) float64 {
	if h.n == 0 {
		return 0
	}
	remaining := (h.n*p + 99) / 100
	for i, n := range h.buckets {
		remaining -= n
		if remaining <= 0 {
			return math.Ceil(math.Pow(1.01, float64(i))) / 1000
		}
	}
	return 0
}

// 单活动节点流程应恰好有两次 TaskChanged：Start 提交、执行结果提交。
// 不同实例上的执行可能早于调用方收到 Start 回执，因此不能假定回执一定先到。
type sample struct {
	begin, exec, end time.Time
	changes          int
}

type monitor struct {
	fixed                                          *workset // 固定规模按活动节点而非两次 TaskChanged 计数
	mu                                             sync.Mutex
	pending                                        map[string]*sample
	ack, queue, latency                            histogram
	recent                                         histogram // 单独统计最近报告周期，便于发现长稳测试后段的退化
	submitted, calls, verified, errors, duplicates atomic.Int64
	scans, updates, rows                           atomic.Int64
	completed                                      chan string
	failed                                         chan error
}

func newMonitor(window int) *monitor {
	return &monitor{pending: make(map[string]*sample), completed: make(chan string, window), failed: make(chan error, 1)}
}

// EngineError 保留首个错误，避免数据库异常时刷屏或阻塞引擎回调。
func (m *monitor) EngineError(err error) {
	m.errors.Add(1)
	select {
	case m.failed <- err:
	default:
	}
}

// slot 仅在持有 mu 时访问。每个记录在通过数据库校验后立即移除。
func (m *monitor) slot(id string) *sample {
	if m.pending[id] == nil {
		m.pending[id] = &sample{}
	}
	return m.pending[id]
}

func (m *monitor) executing(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slot(id)
	m.calls.Add(1)
	if !s.exec.IsZero() {
		m.duplicates.Add(1)
		m.EngineError(errors.New("同一任务重复执行"))
		return
	}
	s.exec = time.Now()
}

// TaskChanged 不查询数据库，只把已经收到两个通知和提交回执的任务交给批量校验协程。
func (m *monitor) TaskChanged(id string) {
	if m.fixed != nil {
		m.fixed.changed(m, id)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slot(id)
	s.changes++
	if s.changes == 2 {
		s.end = time.Now()
		m.complete(id, s)
	} else if s.changes > 2 {
		m.EngineError(errors.New("单节点任务收到额外的状态变更"))
	}
}

func (m *monitor) accepted(id string, begin time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.submitted.Add(1)
	m.ack.add(time.Since(begin))
	s := m.slot(id)
	s.begin = begin
	m.complete(id, s)
}

func (m *monitor) complete(id string, s *sample) {
	if s.begin.IsZero() || s.end.IsZero() {
		return
	}
	if s.exec.IsZero() || s.exec.Before(s.begin) || s.end.Before(s.exec) {
		m.EngineError(errors.New("单节点执行时间或回调顺序异常"))
		return
	}
	m.queue.add(s.exec.Sub(s.begin))
	m.latency.add(s.end.Sub(s.begin))
	m.recent.add(s.end.Sub(s.begin))
	select {
	case m.completed <- id:
	default:
		m.EngineError(errors.New("校验积压超过在途窗口"))
	}
}

func (m *monitor) forget(ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.pending, id)
	}
	m.verified.Add(int64(len(ids)))
}

// instrument 按 durable 的候选投影识别领取；固定规模额外计量执行池的查询和写入放大。
// rows 是 UPDATE 报告的影响行数；真正完成以数据库终态校验为准。
func (m *monitor) instrument(db *gorm.DB) error {
	if m.fixed != nil {
		if err := m.fixed.sql.install(db); err != nil {
			return err
		}
	}
	if err := db.Callback().Query().Before("gorm:query").Register("mysqlstress:scan", func(tx *gorm.DB) {
		if tx.Statement.Table == "tb_graph_run" && slices.Equal(tx.Statement.Selects, []string{"RunID", "TaskID", "LeaseToken"}) {
			// 在第一条候选 SELECT 前等待，不提前持有 Run 行锁或消耗执行租期。
			if m.fixed != nil {
				select {
				case <-m.fixed.gate:
				case <-tx.Statement.Context.Done():
					tx.AddError(tx.Statement.Context.Err())
					return
				}
			}
			m.scans.Add(1)
		}
		if m.fixed != nil {
			tx.Statement.Settings.Store("mysqlstress:begin", time.Now())
		}
	}); err != nil {
		return err
	}
	return db.Callback().Update().After("gorm:update").Register("mysqlstress:claim", func(tx *gorm.DB) {
		if v, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "tb_graph_run" && v["Status"] == graph.RUNNING {
			m.updates.Add(1)
			if tx.Error == nil {
				m.rows.Add(tx.RowsAffected)
			}
		}
		if m.fixed != nil && tx.Error == nil && tx.RowsAffected > 0 {
			m.fixed.sql.updates.Add(tx.RowsAffected)
		}
	})
}

// report 输出 JSONL。interval 的速率按相邻报告计算，final 按整个测试计算；
// 除 recent 外计数、分位数和连接等待为累计口径，内存及连接数为采样时刻的值。
type report struct {
	m                          *monitor
	pools                      []*sql.DB
	out                        *json.Encoder
	begin, prev, checked       time.Time
	scans, verified, submitted int64
	reason                     string // duration、count、signal、binlog_budget 或 error
	binlogStart, binlogGrowth  int64  // 启用预算后统计本轮实例日志净增长
}

func newReport(m *monitor, pools []*sql.DB, out *json.Encoder) *report {
	now := time.Now()
	m.scans.Store(0)
	return &report{m: m, pools: pools, out: out, begin: now, prev: now, checked: now}
}

func (r *report) emit(event string, inflight int, failure error) error {
	m := r.m
	now := time.Now()
	if event == "final" {
		r.prev, r.scans, r.verified, r.submitted = r.begin, 0, 0, 0
	}
	seconds := max(now.Sub(r.prev).Seconds(), 1e-9)
	scans, verified, submitted := m.scans.Load(), m.verified.Load(), m.submitted.Load()
	var waits int64
	var waitTime time.Duration
	var busy, opened int
	for _, p := range r.pools {
		s := p.Stats()
		waits += s.WaitCount
		waitTime += s.WaitDuration
		busy += s.InUse
		opened += s.OpenConnections
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fields := map[string]any{
		"event": event, "time": now, "elapsed_s": now.Sub(r.begin).Seconds(),
		"submitted": submitted, "executions": m.calls.Load(), "verified": verified, "inflight": inflight,
		"start_qps": float64(submitted-r.submitted) / seconds, "verified_qps": float64(verified-r.verified) / seconds,
		"scan_qps": float64(scans-r.scans) / seconds, "scans": scans, "claim_updates": m.updates.Load(), "claim_rows": m.rows.Load(),
		"duplicates": m.duplicates.Load(), "errors": m.errors.Load(), "pool_in_use": busy, "pool_open": opened,
		"pool_waits": waits, "pool_wait_ms": waitTime.Milliseconds(), "goroutines": runtime.NumGoroutine(), "heap_bytes": mem.HeapAlloc, "gc": mem.NumGC,
	}
	m.mu.Lock()
	fields["start_p99_ms"] = m.ack.percentile(99)
	fields["start_to_exec_p99_ms"] = m.queue.percentile(99)
	fields["end_p50_ms"] = m.latency.percentile(50)
	fields["end_p95_ms"] = m.latency.percentile(95)
	fields["end_p99_ms"] = m.latency.percentile(99)
	if m.recent.n > 0 {
		fields["recent_end_p99_ms"] = m.recent.percentile(99)
		m.recent = histogram{}
	}
	m.mu.Unlock()
	if r.binlogStart > 0 {
		fields["binlog_growth_bytes"] = r.binlogGrowth
	}
	if event == "final" {
		fields["ok"] = failure == nil && m.errors.Load() == 0
		fields["stop_reason"] = r.reason
	}
	r.prev, r.scans, r.verified, r.submitted = now, scans, verified, submitted
	return r.out.Encode(fields)
}
