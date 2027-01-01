package durable

import (
	"fmt"
	"sync"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// dispatcher 是单个 Engine 的任务发现入口。只有调度循环查询候选记录，
// 执行协程只接收已取得租约的 Run。candidates 和 results 仅供单行 CAS 路径使用。
type dispatcher struct {
	e          *Engine
	free       int              // 仅调度循环读写；worker 通过 returned 归还，不直接修改计数
	conflicts  int              // 连续未取得任何租约的竞争轮数，不计入数据库故障
	failures   int              // 连续数据库故障轮数，成功访问数据库后重置
	candidates chan job         // 最多缓存一批未领取的候选记录，不消耗租约
	results    chan claimResult // 每个候选恰好返回一次结果，包括竞争失败和关闭时跳过的记录
	jobs       chan *job        // 无缓冲，成功领取后直接交给空闲 worker
	returned   chan struct{}    // 每次执行（含接力）结束后归还一个额度
}

// claimResult 中 job 和 err 都为空表示未取得租约，不应交给 worker。
type claimResult struct {
	job *job
	err error
}

// kickDispatcher 非阻塞地提醒本实例重新扫描。任务仍保存在数据库中，
// 已有通知时不重复发送，调度器会按空闲额度连续领取多个批次。
func (e *Engine) kickDispatcher() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// dispatch 启动固定执行池。批量锁定路径由调度器直接领取，不需要逐行 CAS 的协程与通道。
func (e *Engine) dispatch() {
	d := dispatcher{
		e:        e,
		free:     e.opt.Workers,
		jobs:     make(chan *job),
		returned: make(chan struct{}, e.opt.Workers),
	}
	var wg sync.WaitGroup
	if !e.skipLocked {
		d.candidates = make(chan job, e.opt.ClaimBatchSize)
		d.results = make(chan claimResult)
		for range e.opt.ClaimConcurrency {
			wg.Go(d.claimer)
		}
	}
	for range e.opt.Workers {
		// 执行池仅接收已领取的任务并归还额度，不持有候选队列或调度器的额度计数。
		wg.Go(func() { e.worker(d.jobs, d.returned) })
	}
	d.run()
	// run 返回时已收齐最后一批的领取结果。只有调度循环向这两个通道发送，
	// 关闭后执行中的 worker 仍能写入 returned，容量足以容纳全部未归还的额度。
	if d.candidates != nil {
		close(d.candidates)
	}
	close(d.jobs)
	wg.Wait()
}

// reserve 在查询前预留一批执行额度。满载时忽略任务通知，直到 worker 归还额度或引擎关闭。
// 只有调度循环消费 returned，读取长度后新归还的额度留到下一轮，不会重复计入本批。
func (d *dispatcher) reserve() int {
	if d.free == 0 {
		select {
		case <-d.e.stop.Done():
			return 0
		case <-d.returned:
			d.free++
		}
	}
	for range len(d.returned) {
		<-d.returned
		d.free++
	}
	if d.e.stopping() {
		return 0
	}
	limit := min(d.free, d.e.opt.ClaimBatchSize)
	d.free -= limit
	return limit
}

// run 每次只调度一批，上一批领取完成前不再扫描，
// 避免本实例重复发现仍在领取中的 Run；执行中的节点不阻塞下一批查询。
func (d *dispatcher) run() {
	e := d.e
	timer := time.NewTimer(e.opt.PollInterval)
	defer timer.Stop()
	for !e.stopping() {
		limit := d.reserve()
		if limit == 0 {
			return
		}
		// 本轮扫描覆盖此前已提交的任务。只在查询前消费通知，避免丢失查询期间的新提交。
		select {
		case <-e.kick:
		default:
		}
		claimed, contested, err := d.claimBatch(limit)
		if err != nil && !e.stopping() {
			e.cfg.Fail(fmt.Errorf("durable: claim: %w", err))
		}
		delay, kick := d.nextWait(claimed, contested, err)
		if delay == 0 {
			continue
		}
		timer.Reset(delay)
		select {
		case <-e.stop.Done():
			return
		case <-kick:
		case <-timer.C:
		}
	}
}

// nextWait 区分本轮的领取结果。零延迟表示立即尝试下一批；只有空队列等待允许通知提前唤醒。
// 退避时不消费通知，下一次扫描仍覆盖等待期间的提交。没有执行额度时由 reserve 独立阻塞。
func (d *dispatcher) nextWait(claimed int, contested bool, err error) (time.Duration, <-chan struct{}) {
	poll := d.e.opt.PollInterval
	if err != nil {
		// 同批部分成功时已取得的租约照常执行，但不能因此忽略其他领取操作的故障。
		d.conflicts = 0
		d.failures++
		return backoff(poll, d.failures), nil
	}
	d.failures = 0
	if contested {
		// 首次竞争未命中立即补查。持续竞争按 1ms 起点指数抖动，最多 64ms，
		// 也不超过正常的空闲轮询间隔，避免长轮询配置拖慢积压任务。
		d.conflicts++
		if d.conflicts == 1 {
			return 0, nil
		}
		base := min(time.Millisecond, max(time.Nanosecond, poll/2))
		return boundedBackoff(base, d.conflicts-1, poll), nil
	}
	d.conflicts = 0
	if claimed > 0 {
		return 0, nil
	}
	return poll, d.e.kick
}

// scanPending 统一两种领取方式的候选范围和顺序。锁定路径由调用方传入带行锁的事务查询。
func scanPending(db *gorm.DB, now int64, limit int) ([]job, error) {
	var pending []job
	err := db.Model(&DurableRun{}).Select("RunID", "TaskID", "LeaseToken").
		Where(map[string]any{"EngineKind": engine.KindDurable, "Status": graph.PENDING}).
		Where(clause.Lte{Column: engine.Col("AvailableAt"), Value: now}).
		Order(engine.Asc("AvailableAt")).Order(engine.Asc("RunID")).Limit(limit).Find(&pending).Error
	return pending, err
}

// claimBatch 接管 reserve 预留的 limit 个额度。每个额度要么在本函数中退回，
// 要么随成功领取的 Run 移交给 worker，由 worker 在执行及接力全部结束后归还。
// contested 表示整批 CAS 未命中或查询、更新遇到可重试的锁冲突，与没有到期的 Run 区分。
func (d *dispatcher) claimBatch(limit int) (claimed int, contested bool, err error) {
	e := d.e
	if e.skipLocked {
		// 事务提交前不发送任务。即使此时收到正常关闭请求，已提交的租约仍须交付。
		jobs, contested, err := e.claimLocked(limit)
		d.free += limit - len(jobs)
		for i := range jobs {
			d.jobs <- &jobs[i]
		}
		return len(jobs), contested, err
	}
	// 这里只读取候选，尚未取得租约。关闭时可以取消查询以及对数据库连接的等待。
	pending, err := scanPending(e.cfg.DB.WithContext(e.stop), e.cfg.Now().UnixMilli(), limit)
	if err != nil || len(pending) == 0 || e.stopping() {
		d.free += limit
		if engine.Retryable(err) {
			return 0, true, nil
		}
		return 0, false, err
	}
	// 只为实际查到的候选保留额度；不足一批的部分无需等待 CAS 完成。
	d.free += limit - len(pending)
	// candidates 可容纳整批未领取记录，发送不依赖领取协程先交回结果。
	for _, j := range pending {
		d.candidates <- j
	}
	for range pending {
		result := <-d.results
		if result.job != nil {
			d.jobs <- result.job
			claimed++
		} else {
			// CAS 未命中、数据库报错或关闭时跳过的候选都不会交付 worker。
			d.free++
		}
		if err == nil {
			err = result.err
		}
	}
	return claimed, claimed == 0 && err == nil, err
}

// claimer 在真正发起 CAS 时计算租约，候选等待时间不计入租期。
// 关闭后不再发起新领取，仍逐条应答，保证调度循环可以收齐本批结果。
func (d *dispatcher) claimer() {
	for candidate := range d.candidates {
		var result claimResult
		if !d.e.stopping() {
			result.job, result.err = d.e.lease(candidate, d.e.cfg.Now().UnixMilli())
		}
		d.results <- result
	}
}
