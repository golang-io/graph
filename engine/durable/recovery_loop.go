package durable

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/golang-io/graph/engine"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// recoveryScan 只由恢复协程持有。每类候选各自维护游标及查询退避，
// 避免某类积压占用整轮预算，或某张表查询失败导致其他恢复操作一起停顿。
type recoveryScan struct {
	name     string
	page     func(*recoveryScan) (string, error)
	after    string
	parent   string    // 仅取消补偿使用，和 after 一起定位上一页末尾的 (ParentTaskID, TaskID)
	cutoff   time.Time // 同一次分页遍历固定到期边界，不追赶不断到期的新任务
	next     time.Time // 调度等待使用本地单调时钟，不受测试用业务时钟偏移影响
	failures int
	retryAt  map[string]time.Time // 仅记录本实例暂缓的异常候选，不改变数据库业务状态
}

// recoverLoop 首轮立即执行。每次每类最多处理一页，满页也要等待再继续；
// 所有查询和等待都能由 Close 中止，已开始的状态写回仍完成自己的事务。
func (e *Engine) recoverLoop() {
	scans := []recoveryScan{
		{name: "expired", page: e.reclaimExpired},
		{name: "wake", page: e.wakeDue},
		{name: "child_done", page: e.redeliverChildDone},
		{name: "cancel", page: e.redeliverCancel},
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-e.stop.Done():
			return
		case <-timer.C:
		}
		var next time.Time
		for i := range scans {
			if e.stopping() {
				return
			}
			s := &scans[i]
			if !time.Now().Before(s.next) {
				e.recoverPage(s)
			}
			if next.IsZero() || s.next.Before(next) {
				next = s.next
			}
		}
		timer.Reset(time.Until(next))
	}
}

// recoverPage 仅在候选查询失败时保留游标退避。单条处理失败由 processPage 上报，
// 仍推进游标，暂缓后再试；失败记录既不会堵住页首，也不会被永久排除。
func (e *Engine) recoverPage(s *recoveryScan) {
	if s.after == "" {
		s.cutoff = e.cfg.Now()
	}
	after, err := s.page(s)
	base := e.opt.RecoveryInterval
	if err != nil {
		if !e.stopping() {
			e.cfg.Fail(fmt.Errorf("durable: recover %s: %w", s.name, err))
		}
		s.failures++
		s.next = time.Now().Add(backoff(base, s.failures))
		return
	}
	s.after, s.failures = after, 0
	if after != "" {
		base = e.opt.RecoveryBatchInterval
	}
	// 首轮仍立即扫描；此后每类独立增加不足 10% 的随机等待，错开同时上线的实例。
	// 只增加不缩短，保证积压时的批次间隔仍是限速下界。查询失败已由 backoff 加入抖动。
	s.next = time.Now().Add(base).Add(rand.N(max(base/10, time.Nanosecond)))
}

// candidates 所有实例按主键分页扫描共享候选。实例退出不改变其他实例的扫描范围，
// 重复发现的记录由回收 CAS 或写回事务中的状态复核处理。
func (e *Engine) candidates(s *recoveryScan, key string) *gorm.DB {
	return e.recoveryQuery(s, key).Where(clause.Gt{Column: engine.Col(key), Value: s.after}).
		Order(engine.Asc(key))
}

// recoveryQuery 统一页大小、关闭信号及单条异常隔离。游标和排序由各自的索引顺序决定。
func (e *Engine) recoveryQuery(s *recoveryScan, key string) *gorm.DB {
	db := e.cfg.DB.WithContext(e.stop).Limit(e.opt.RecoveryBatchSize)
	// 在 LIMIT 之前排除暂缓项，避免每轮都读取同一批损坏的大字段、占满健康候选的名额。
	if len(s.retryAt) != 0 {
		now := time.Now()
		skip := make([]any, 0, len(s.retryAt))
		for id, at := range s.retryAt {
			if !now.Before(at) {
				delete(s.retryAt, id)
				continue
			}
			skip = append(skip, id)
		}
		if len(skip) != 0 {
			db = db.Where(clause.Not(clause.IN{Column: engine.Col(key), Values: skip}))
		}
	}
	return db
}

// processPage 按查询顺序逐条处理。错误包含候选主键，ErrNotFound 表示目标已被移除。
// 返回空串表示本次遍历结束；满页时即使最后一条失败，也从它之后继续。
func processPage[T any](e *Engine, s *recoveryScan, rows []T, apply func(T) (string, error)) string {
	var last string
	for _, row := range rows {
		if e.stopping() {
			break
		}
		id, err := apply(row)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			// 每个扫描器最多隔离 128 条、持续一个租期；限制内存及 SQL 参数数量。
			// 超过容量时仍依靠分页向前推进，不丢弃任务，也不阻止其他实例在修复后接管。
			if s.retryAt == nil {
				s.retryAt = make(map[string]time.Time)
			}
			if len(s.retryAt) < 128 {
				s.retryAt[id] = time.Now().Add(e.opt.LeaseDuration)
			}
			e.cfg.Fail(fmt.Errorf("durable: recover %s id %s: %w", s.name, id, err))
		}
		last = id
	}
	if len(rows) < e.opt.RecoveryBatchSize {
		return ""
	}
	return last
}
