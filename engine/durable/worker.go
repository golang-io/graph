package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/internal/jsonx"
	"gorm.io/gorm/clause"
)

// 调度模型（设计文档 8.2、8.3）：
//   - Run 行即任务队列，不设单独的队列表。调度器用索引 IdxRunClaim
//     (EngineKind, Status, AvailableAt) 扫描到期的 PENDING Run。
//   - 租约、失联次数与已保存的结果是本引擎的策略数据，位于 DurableRun（列 LeaseUntil、LeaseToken、LostCount、Result）。
//   - 支持 SKIP LOCKED 的 MySQL/InnoDB 在短事务内锁定并批量更新 Run（mysql.go）；
//     其他环境以及接力领取使用单行条件更新（CAS）。两条路径都不锁 Task 行，
//     只领取已到期的 PENDING Run，并将每行的 LeaseToken 加 1。
//   - 活动节点在事务外执行，期间每 LeaseDuration/3 续租（条件带 LeaseToken）；续租未命中说明
//     Run 已被取消、落选或租约已被回收，立即中断执行，结果因 Run 状态或令牌不一致被丢弃。
//   - 执行结束后分两步：先用单行条件更新把结果写入自己的 Run（DurableRun.Result，条件 RUNNING 且 LeaseToken 一致，不锁 Task 行），
//     再以 ActivityDone 写回（store.go 的 event）。第二步失败或进程在两步之间退出时结果不丢失，
//     恢复扫描在租约过期后直接应用它（recover.go），节点不会因此重新执行。
//   - worker 可有限次直接接力；写回后仍有未接力的到期 Run 时通知调度器。
//   - 领取与恢复扫描遇到数据库错误时按带抖动的指数退避等待，避免数据库故障期间高频空转。

// job 标识一个 Run 及其租约令牌，领取查询、lease、恢复扫描与执行共用；字段直接接收 tb_graph_run 的同名列。
// LeaseToken 的含义取决于来源：
//   - scanPending 查询读出的是领取前的值，供单行 CAS 比较或在行锁保护下递增；
//   - 领取成功后返回的副本已加 1，即本次领取持有的令牌，续租与写回都要求 Run 的 LeaseToken 与之一致；
//   - 恢复扫描读出的是当前持有者的令牌，用于确认回收时 Run 未被重新领取。
//
// LeaseUntil 记录本次领取或最近一次成功续租写入的租约到期时刻（Unix 毫秒），供 heartbeat 在数据库报错时判断租约是否已过期。
type job struct {
	RunID      string `gorm:"column:RunID"`
	TaskID     string `gorm:"column:TaskID"`
	LeaseToken int64  `gorm:"column:LeaseToken"`
	LeaseUntil int64  `gorm:"-"`
}

// worker 阻塞接收已领取的 Run。只由调度器关闭 jobs，正常关闭时仍接收在途领取的结果。
// 每次交付只归还一个额度；执行失败、取消、租约失效及接力结束都从 process 返回此处。
func (e *Engine) worker(jobs <-chan *job, returned chan<- struct{}) {
	for j := range jobs {
		e.process(j)
		returned <- struct{}{}
	}
}

// backoff 为领取和恢复扫描的数据库故障设置退避上限，连续失败从 1 开始计数。
func backoff(base time.Duration, failures int) time.Duration {
	limit := min(time.Minute, max(5*time.Second, base*16))
	return boundedBackoff(base, failures, limit)
}

// boundedBackoff 先限制指数增长的上界，再在上界的后半段随机取值。
// 若先随机再截断，持续竞争的多个实例在达到上限后会退化为相同的固定重试间隔。
func boundedBackoff(base time.Duration, failures int, limit time.Duration) time.Duration {
	ceil := min(base<<min(failures, 6), limit)
	floor := max(base, ceil/2)
	return floor + rand.N(max(ceil-floor, 1))
}

// lease 用条件更新领取 j 指向的 Run：PENDING → RUNNING，LeaseToken 加 1，写入租约到期时刻。
// j.LeaseToken 是领取前读到的令牌；成功时返回令牌加 1 后的 job，即本次领取持有的令牌。
// 执行归属只由 LeaseToken 判断（续租、保存结果、写回都以它为条件），不记录持有者。
// 未命中（已被其他 worker 领取、已被写回修改、尚未到期）或遇到可重试的锁冲突时返回 nil。
func (e *Engine) lease(j job, now int64) (*job, error) {
	// 调度领取与直接接力共用最后的关闭检查。已经发出的 CAS 仍等待数据库确认，
	// 避免更新成功却因关闭时丢弃回执而无人接收租约。
	if e.stopping() {
		return nil, nil
	}
	until := now + e.opt.LeaseDuration.Milliseconds()
	res := e.cfg.DB.Model(&DurableRun{}).
		Where(map[string]any{"RunID": j.RunID, "Status": graph.PENDING, "LeaseToken": j.LeaseToken}).
		Where(clause.Lte{Column: engine.Col("AvailableAt"), Value: now}).
		Updates(map[string]any{"Status": graph.RUNNING,
			"LeaseUntil": until, "LeaseToken": j.LeaseToken + 1})
	if res.Error != nil {
		if engine.Retryable(res.Error) {
			return nil, nil
		}
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, nil
	}
	j.LeaseToken++
	j.LeaseUntil = until
	return &j, nil
}

// process 每次分发从零开始计数，首次执行不占接力次数。正常关闭时交还未执行的 Run，
// Close 超时取消 life 后由存活实例回收过期租约。
func (e *Engine) process(j *job) {
	// 快照只属于本次分发的接力链；退出后释放，不跨 worker 或调度批次缓存。
	var snapshot *engine.Task
	for relays := 0; j != nil && e.life.Err() == nil; relays++ {
		b, err := e.execute(j, snapshot)
		if err != nil {
			e.cfg.Fail(fmt.Errorf("durable: run %s: %w", j.RunID, err))
			return
		}
		if b == nil {
			return
		}
		// 达到上限（含负数禁用）时让后继参与正常调度。跨 Task 投递可能阻塞，
		// 此时沿用先通知再投递的顺序，避免提前领取却不能立即开始续租。
		if relays >= e.opt.MaxRelayCount || len(b.after) != 0 {
			e.settle(b)
			return
		}
		j = e.relay(b)
		snapshot = b.head
	}
}

// relay 处理无需跨 Task 投递的提交，完成本地通知后只对首条到期记录尝试一次 CAS。
// 唯一后继接力成功时不唤醒调度器；未命中、报错或还有其他到期分支时交给调度器扫描。
func (e *Engine) relay(b *batch) *job {
	r, more := e.notifyLocal(b)
	if r == nil || e.stopping() {
		return nil
	}
	j, err := e.lease(job{RunID: r.RunID, TaskID: r.TaskID, LeaseToken: r.LeaseToken}, e.cfg.Now().UnixMilli())
	if j == nil || more {
		e.kickDispatcher()
	}
	if err != nil && !e.stopping() {
		e.cfg.Fail(fmt.Errorf("durable: relay: %w", err))
	}
	return j
}

// handoff 只交还尚未调用执行器的 Run。旧令牌不能交还新租约，也不能覆盖已保存的结果。
// 正常交接不计失联或业务重试；若关闭超时或写库失败，其他实例仍可按租约过期回收。
func (e *Engine) handoff(j *job) error {
	return e.cfg.DB.WithContext(e.life).Model(&DurableRun{}).
		Where(map[string]any{"RunID": j.RunID, "Status": graph.RUNNING, "LeaseToken": j.LeaseToken, "Result": nil}).
		Updates(map[string]any{"Status": graph.PENDING, "LeaseUntil": 0}).Error
}

// execute 执行已领取的活动节点：事务外执行并续租，结束后先保存结果（saveResult），再写回应用它。
// 返回 nil batch 表示没有写回：Run 已不由本次领取持有，或 Close 到期中断了执行（Run 保持 RUNNING，由租约过期回收）。
// 活动节点无法准备调用（图与注册表不一致）属于引擎缺陷，写入 kernel.Fail 的结果，Task FAILED。
func (e *Engine) execute(j *job, snapshot *engine.Task) (*batch, error) {
	// 领取提交可能晚于关闭请求。AvailableAt 在领取前已到期，交还后其他实例可直接领取。
	if e.stopping() {
		return nil, e.handoff(j)
	}
	// 领取提交、数据库回执和任务交付都可能消耗租期。过期后即使状态仍为 RUNNING，
	// 其他实例也可能正在回收该 Run，不再登记本地执行或调用业务节点。
	remaining := time.Duration(j.LeaseUntil-e.cfg.Now().UnixMilli()) * time.Millisecond
	if remaining <= 0 {
		return nil, nil
	}
	// 续租从领取后立即开始：载入 Task、Run 与编译需要多次访问数据库，
	// 网络延迟较大时这段时间可能超过租约，若等到执行节点时才续租，Run 会在执行前就被回收。
	// stop 结束续租并等待续租 goroutine 退出，可重复调用。
	ctx, cancel := context.WithCancel(e.life)
	// 退出时只删除本次登记，不能误删同一 Run 再次领取后的执行记录。
	x := &localExec{token: j.LeaseToken, cancel: cancel}
	e.local.Store(j.RunID, x)
	defer e.local.CompareAndDelete(j.RunID, x)
	beat := e.heartbeat(ctx, cancel, j, remaining)
	stop := func() { cancel(); <-beat }
	defer stop()

	// 两次加载共用本次执行的上下文。主动取消导致的查询中断不是存储故障，
	// 但其他数据库错误仍由 process 上报。
	db := e.cfg.DB.WithContext(ctx)
	// 接力时省去 Graph/Input，仍读取实时策略及当前 Run，保留租约、节点位置和等待状态复核。
	t, err := readTask(db, j.TaskID, snapshot)
	var r DurableRun
	if err == nil {
		err = db.Where(map[string]any{"RunID": j.RunID}).Take(&r).Error
	}
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return nil, nil
		}
		return nil, err
	}
	if ctx.Err() != nil || !j.owns(&r) {
		return nil, nil
	}
	a, err := kernel.NewActivity(e.cfg.Nodes, t, &r.Run)
	// 准备期间也可能发生取消、失租或关闭超时。业务执行器未必会主动检查 ctx，
	// 因此在调用前再次确认，不能仅依赖执行后的结果丢弃。
	if ctx.Err() != nil {
		return nil, nil
	}
	// 加载期间收到正常关闭请求时停止续租并交接。执行器一旦开始就必须等它返回，
	// 否则新实例可能与原实例同时调用下游。
	if e.stopping() {
		stop()
		return nil, e.handoff(j)
	}
	if err != nil {
		return e.event(context.Background(), j.TaskID, writeRequest{snapshot: t, owner: j, fail: err})
	}

	out, runErr := a.Run(ctx)
	if ctx.Err() != nil {
		return nil, nil
	}
	// Result 落盘前仍需续租：序列化、连接等待和写入都可能超过剩余租约。
	// 保存后恢复扫描可以直接应用结果，不必重新执行节点，此时才停止续租。
	saved, err := e.saveResult(ctx, j, a.Done(out, runErr))
	stop()
	if e.life.Err() != nil || errors.Is(err, context.Canceled) {
		return nil, nil
	}
	if err != nil || !saved {
		// 保存失败时 Run 保持 RUNNING、没有结果，由租约过期回收（与进程退出相同）；未命中说明已不由本次领取持有。
		return nil, err
	}
	// 只合并数据库内已经保存的结果，不等待其他执行器。
	return e.event(context.Background(), j.TaskID, writeRequest{snapshot: t, owner: j})
}

// saveResult 把执行结果写入本次领取持有的 Run：单行条件更新（RUNNING 且 LeaseToken 一致），不锁 Task 行，
// 因此不与其他 worker 的写回竞争。返回 false 表示 Run 已不由本次领取持有（已取消、落选或租约已被回收），结果丢弃。
func (e *Engine) saveResult(ctx context.Context, j *job, d kernel.ActivityDone) (bool, error) {
	res := e.cfg.DB.WithContext(ctx).Model(&DurableRun{}).
		Where(map[string]any{"RunID": j.RunID, "Status": graph.RUNNING, "LeaseToken": j.LeaseToken}).
		Select("Result").Updates(&DurableRun{Result: resultOf(d)})
	return res.RowsAffected == 1, res.Error
}

// resultOf 把执行结果转为 DurableRun.Result 的存储形式。输出无法序列化为 JSON 时改记为执行失败
// （与内核对活动节点非法输出的处理一致：按 MaxAttempts 重试，耗尽后走错误出口），避免结果永远写不进库。
func resultOf(d kernel.ActivityDone) *RunResult {
	res := &RunResult{Seq: d.Seq, Attempt: d.Attempt}
	// 执行失败只保存错误；部分输出不参与重试判定，无需序列化。
	if d.Err != nil {
		res.Error = d.Err.Error()
		if res.Error == "" {
			res.Error = "activity failed"
		}
	} else if raw, err := json.Marshal(d.Output); err != nil {
		res.Error = fmt.Sprintf("node output is not JSON serializable: %v", err)
	} else {
		res.Output = raw
	}
	return res
}

// doneOf 由 DurableRun.Result 还原 ActivityDone；Seq、Attempt 取自保存时的结果。
func doneOf(r *DurableRun) kernel.ActivityDone {
	res := r.Result
	d := kernel.ActivityDone{RunID: r.RunID, Seq: res.Seq, Attempt: res.Attempt}
	if res.Error != "" {
		d.Err = errors.New(res.Error)
		return d
	}
	if len(res.Output) > 0 {
		if err := jsonx.DecodeStored(res.Output, &d.Output); err != nil {
			d.Err = fmt.Errorf("decode stored result: %v", err)
		}
	}
	return d
}

// owns 只承认仍由本次领取持有的 Run，取消、落选或被重新领取后不得推进任务。
func (j *job) owns(r *DurableRun) bool {
	return r != nil && r.Status == graph.RUNNING && r.LeaseToken == j.LeaseToken
}

// maxResultsPerWrite 限制持有 Task 行锁期间一次处理的活动数。
const maxResultsPerWrite = 8

// savedResults 优先应用获得 Task 锁的 worker 自身结果，其余按 RunID 选取。
// 各行的 Result 已在对应租约下独立落库；写回仍逐行核对读取时的 Status 和 LeaseToken。
func savedResults(j *job, runs map[string]*DurableRun) act {
	first := runs[j.RunID]
	if first.Result == nil {
		return act{}
	}
	done := doneOf(first)
	if !done.Current(&first.Run) {
		return act{}
	}
	if len(runs) == 1 {
		return act{ev: done}
	}
	// 恢复积压可能远大于本批上限。只保留最小的几个 ID，不对全部结果排序。
	var ids [maxResultsPerWrite - 1]string
	n := 0
	for id, r := range runs {
		if id == j.RunID || r.Status != graph.RUNNING || r.Result == nil ||
			r.Result.Seq != r.Seq || r.Result.Attempt != r.Attempt {
			continue
		}
		i, _ := slices.BinarySearch(ids[:n], id)
		if i < len(ids) {
			n = min(n+1, len(ids))
			copy(ids[i+1:n], ids[i:n-1])
			ids[i] = id
		}
	}
	if n == 0 {
		return act{ev: done}
	}
	group := make(kernel.ActivityBatch, 1, n+1)
	group[0] = done
	for _, id := range ids[:n] {
		group = append(group, doneOf(runs[id]))
	}
	return act{ev: group}
}

// heartbeat 首次按交付时剩余租期的 1/3 续租，之后每 LeaseDuration/3 续租，条件带 LeaseToken：
//   - 续租成功（RowsAffected == 1）时推进本地已知的租约到期时刻 leaseUntil；
//   - 续租未命中（Error == nil && RowsAffected == 0）说明租约已被收回或 Run 已离开 RUNNING，立即中断执行；
//   - 数据库访问报错（Error != nil）时上报 Observer.EngineError；若当前时刻已达到或超过本地 leaseUntil，
//     说明租约在库中已到期、其他进程随时可能通过恢复扫描重新领取，立即中断执行以避免重复执行外部副作用。
//
// 返回的 channel 在续租 goroutine 退出后关闭。
//
// heartbeat extends the lease every LeaseDuration/3 and cancels ctx if the lease is lost or expires after DB errors.
func (e *Engine) heartbeat(ctx context.Context, cancel context.CancelFunc, j *job, remaining time.Duration) <-chan struct{} {
	done := make(chan struct{})
	leaseUntil := j.LeaseUntil
	go func() {
		defer close(done)
		// 回执较慢时，按完整租期等待第一次心跳可能晚于当前租约的到期时间。
		period := e.opt.LeaseDuration / 3
		tick := time.NewTimer(min(period, remaining/3))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			now := e.cfg.Now()
			rem := time.Duration(leaseUntil-now.UnixMilli()) * time.Millisecond
			if rem <= 0 {
				cancel()
				return
			}
			// 从发起续租时计时，数据库响应耗时不叠加到下次续租间隔。
			tick.Reset(period)
			nextUntil := now.Add(e.opt.LeaseDuration).UnixMilli()
			qctx, qcancel := context.WithTimeout(ctx, rem)
			expireTimer := time.AfterFunc(rem, cancel)
			res := e.cfg.DB.WithContext(qctx).Model(&DurableRun{}).
				Where(map[string]any{"RunID": j.RunID, "Status": graph.RUNNING, "LeaseToken": j.LeaseToken}).
				Update("LeaseUntil", nextUntil)
			expireTimer.Stop()
			qcancel()
			if res.Error != nil {
				if ctx.Err() != nil && (e.stopping() || errors.Is(res.Error, context.Canceled)) {
					return
				}
				e.cfg.Fail(fmt.Errorf("durable: heartbeat run %s: %w", j.RunID, res.Error))
				left := time.Duration(leaseUntil-e.cfg.Now().UnixMilli()) * time.Millisecond
				if left <= 0 || errors.Is(res.Error, context.DeadlineExceeded) {
					cancel()
					return
				}
				// 首次续租失败时剩余租期可能不足一个正常间隔，最迟在旧租约到期时复核。
				if rem < period {
					tick.Reset(left)
				}
				continue
			}
			if res.RowsAffected == 0 {
				cancel()
				return
			}
			leaseUntil = nextUntil
		}
	}()
	return done
}

// localExec 是本进程内一次执行中的活动节点。
type localExec struct {
	token  int64
	cancel context.CancelFunc
}

// interruptLocal 仅中断令牌匹配的本地执行。其他进程通过续租未命中发现取消或失租。
func (e *Engine) interruptLocal(runID string, token int64) {
	if v, ok := e.local.Load(runID); ok {
		if x := v.(*localExec); x.token == token {
			x.cancel()
		}
	}
}
