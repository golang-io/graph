// Package durable 是数据库持久化的执行引擎（设计文档第 8 节）。
//
// 本引擎的边界：
//   - 图语义全部由 engine/kernel 的 Apply 决定；本包只负责调度与持久化。本包的策略数据（租约、
//     已保存的结果、子 Task 的等待标记）定义在本包的表行结构 DurableTask / DurableRun 中，engine 与内核不感知（设计文档第 2 节）；
//   - 每次写回是一个事务：锁 Task 行 → 读取该 Task 的全部 Run 并按 Awaited 构造等待视图 → Apply → 写回 → 提交（store.go）；
//   - Run 行即任务队列：调度器统一发现到期的 PENDING Run。支持 SKIP LOCKED 的 MySQL/InnoDB
//     在短事务内批量领取，其他环境用单行条件更新竞争领取；两条路径都递增 LeaseToken，
//     worker 在事务外执行活动节点并定期续租（worker.go）；
//   - 按 GraphID 引用的子图在事务外加载：Apply 返回 Changes.NeedGraphs 时回滚，加载后重做事务（store.go txn）；
//   - 执行结果先用单行条件更新写入自己的 Run（DurableRun.Result，不锁 Task 行），再在写回事务中应用；
//     同一 Task 的多个已保存结果可合并提交，按有效结果逐条计入 Version 和提交通知；
//     写回失败时结果仍在库中，恢复扫描在租约过期后应用它，不重新执行节点；
//   - 写回事务内只有本事务的读写与纯计算（kernel.Apply），Observer 回调在提交后调用；
//   - 跨 Task 动作（NotifyParent / CancelChild）在提交后各自用独立事务投递；
//     进程在提交后、投递前退出时，由恢复扫描根据状态补发（recover.go）；
//   - 进程崩溃后从数据库状态继续：租约过期的 Run 已保存结果的直接应用；否则视为执行器失联，
//     由本引擎用单行条件更新放回 PENDING 重新领取（LostCount 加 1、Attempt 不变，不经过内核），
//     失联超过 MaxLost 次时以执行失败（ActivityDone）交给内核，按业务重试策略处理（recover.go）。
//
// Package durable persists every state change in a database transaction and resumes after crashes.
package durable

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/kernel"
	"gorm.io/gorm"
)

// Options 是 durable 的调度参数；零值使用默认值。
type Options struct {
	Workers       int           // 本进程的 worker 数，默认 CPU 数（至少 2）
	LeaseDuration time.Duration // 执行租约，默认 30s；每 1/3 续租一次
	PollInterval  time.Duration // 没有可领取的 Run 时的轮询间隔，默认 100ms
	// RecoveryMode 为 true 时完全只读：不启动 worker 与恢复扫描、不回收租约、不补发投递，
	// 拒绝 Start 与 Signal，只允许查询，便于运维检查数据库中的执行状态（迁移计划第 34 条）。
	RecoveryMode bool
	// RecoveryInterval 是检查过期租约和待补偿事件的基础周期，默认取 2s 和租期的 1/3 中较小者。
	// 首轮立即扫描，后续正常周期和满页间隔额外增加不足 10% 的随机等待。
	RecoveryInterval time.Duration
	// RecoveryBatchSize 限制每类恢复扫描每页处理的候选数（默认 64，最大 500）。
	// RecoveryBatchInterval 是满页后继续扫描前的最短等待（默认 250ms，上限为正常扫描周期）。
	RecoveryBatchSize     int
	RecoveryBatchInterval time.Duration

	// ClaimBatchSize 是单次领取的批次上限，非正值默认 32，最大为 Workers。
	ClaimBatchSize int
	// ClaimConcurrency 是调度器并发领取（CAS）的上限，非正值默认 4，SQLite 默认 1；
	// 显式设置的正值同样不超过 ClaimBatchSize。MySQL 批量锁定路径不启动 CAS 领取池。
	ClaimConcurrency int
	// MaxRelayCount 是每次调度分发后可直接接力的次数，不计首次执行；零值默认 8，负数禁用接力。
	// 达到上限后归还执行额度，后继 Run 由调度器按到期顺序重新领取。
	MaxRelayCount int
}

// normalize 按当前实例的数据库方言补齐默认值，先确定执行额度，再限制批次和领取并发数。
func (o Options) normalize(dialect string) Options {
	if o.Workers <= 0 {
		o.Workers = max(2, runtime.NumCPU())
	}
	if o.ClaimBatchSize <= 0 {
		o.ClaimBatchSize = 32
	}
	o.ClaimBatchSize = min(o.ClaimBatchSize, o.Workers)
	if o.ClaimConcurrency <= 0 {
		o.ClaimConcurrency = 4
		// SQLite 同一时刻只有一个写事务，默认串行领取，仍允许调用方显式调整。
		if dialect == "sqlite" {
			o.ClaimConcurrency = 1
		}
	}
	o.ClaimConcurrency = min(o.ClaimConcurrency, o.ClaimBatchSize)
	if o.MaxRelayCount == 0 {
		o.MaxRelayCount = 8
	}
	if o.LeaseDuration <= 0 {
		o.LeaseDuration = 30 * time.Second
	}
	if o.RecoveryInterval <= 0 {
		o.RecoveryInterval = min(2*time.Second, o.LeaseDuration/3)
	}
	if o.RecoveryBatchSize <= 0 {
		o.RecoveryBatchSize = 64
	}
	o.RecoveryBatchSize = min(o.RecoveryBatchSize, 500)
	if o.RecoveryBatchInterval <= 0 {
		o.RecoveryBatchInterval = 250 * time.Millisecond
	}
	o.RecoveryBatchInterval = min(o.RecoveryBatchInterval, o.RecoveryInterval)
	if o.PollInterval <= 0 {
		o.PollInterval = 100 * time.Millisecond
	}
	return o
}

// Engine 是 durable 引擎。
//
// 生命周期使用两个 context：
//   - stop：StopScheduling 或 Close 时取消，停止领取、接力和恢复扫描；
//     Runtime 已接纳但还在路由中的 Start / Signal 仍可进入，直到引擎自身 Close 开始；
//   - life：Close 的 ctx 到期时取消，中断仍在执行的活动节点并丢弃其结果（Run 保持 RUNNING，由租约过期回收）。
//
// 候选查询和恢复扫描的只读查询随 stop 取消；已开始的领取写入和状态写回事务不受 stop 中断。
// 活动加载、执行、续租与结果保存使用 life 派生的上下文，正常关闭期间仍可完成。
type Engine struct {
	cfg engine.EngineConfig
	opt Options
	// skipLocked 仅在启动时检测一次，启动调度器后不再改变领取方式。
	skipLocked bool

	mu                     sync.Mutex
	closeDone              chan struct{} // 首次 Close 在 mu 保护下创建，所有后台工作结束后关闭
	stop, life             context.Context
	cancelStop, cancelLife context.CancelFunc
	wg                     sync.WaitGroup // 调度器（含领取池、执行池）、恢复扫描与在途写入调用（Start / Signal）
	kick                   chan struct{}  // 容量 1：有到期 Run 待扫描，不记录任务数量
	local                  sync.Map       // RunID → 本进程执行中节点的取消函数

	// drop 只供测试使用：返回 true 的提交后投递被丢弃，模拟「提交后、投递前进程退出」。
	drop atomic.Pointer[func(kernel.Command) bool]
}

var (
	_ engine.Engine  = (*Engine)(nil)
	_ engine.Builder = Build
)

// Build 是使用默认 Options 的 engine.Builder。
func Build(ctx context.Context, cfg engine.EngineConfig) (engine.Engine, error) {
	return With(Options{})(ctx, cfg)
}

// With 返回使用指定 Options 的 engine.Builder。
// 启动不校验或迁移表结构。普通实例探测领取能力后启动调度与恢复；
// RecoveryMode 仅提供查询，不启动后台工作。
func With(opt Options) engine.Builder {
	return func(ctx context.Context, cfg engine.EngineConfig) (engine.Engine, error) {
		if err := cfg.Check(); err != nil {
			return nil, err
		}
		opt := opt.normalize(cfg.DB.Dialector.Name())
		e := &Engine{
			cfg: cfg, opt: opt,
			kick: make(chan struct{}, 1),
		}
		e.stop, e.cancelStop = context.WithCancel(context.Background())
		e.life, e.cancelLife = context.WithCancel(context.Background())
		if opt.RecoveryMode {
			return e, nil
		}
		e.skipLocked = supportsSkipLocked(ctx, cfg.DB)
		// 能力探测允许降级为 CAS，但调用方已取消构造时不能启动后台协程。
		if err := ctx.Err(); err != nil {
			e.cancelStop()
			e.cancelLife()
			return nil, err
		}
		// 恢复扫描与调度互不等待；调度器负责等两个协程池退出后再返回。
		e.wg.Go(e.recoverLoop)
		e.wg.Go(e.dispatch)
		return e, nil
	}
}

// Kind 返回引擎标识。
func (e *Engine) Kind() string { return engine.KindDurable }

// admit 检查引擎是否接受写入类调用（Start / Signal）并登记在途调用计数，调用方完成后须调用 e.wg.Done()。
func (e *Engine) admit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.opt.RecoveryMode {
		return fmt.Errorf("%w: engine is in recovery mode", engine.ErrUnsupported)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// 仅在 Close 开始后禁止登记新写入；提前停止调度不代表上层已排空在途请求。
	if e.closeDone != nil {
		return fmt.Errorf("%w: engine closed", engine.ErrUnsupported)
	}
	e.wg.Add(1)
	return nil
}

// Start 校验图、构造 Task，在一个事务内插入 Task 并应用 Started（执行到第一批活动节点或等待点），返回回执。
func (e *Engine) Start(ctx context.Context, req engine.StartRequest) (engine.Receipt, error) {
	if err := e.admit(ctx); err != nil {
		return engine.Receipt{}, err
	}
	defer e.wg.Done()
	// Task 创建时间由引擎时钟确定；每次写回事务再读取本次推进时间。
	t, err := kernel.NewTask(engine.KindDurable, req, e.cfg.Nodes, kernel.Env{Now: e.cfg.Now()})
	if err != nil {
		return engine.Receipt{}, err
	}
	b, err := e.txn(ctx, func(tx *gorm.DB, b *batch) error {
		// 首次写入没有历史 Run，旧行索引为 nil，和子 Task 初始化走同一路径。
		return e.applyIn(tx, t, nil, nil, act{ev: kernel.Started{}}, b)
	})
	if err != nil {
		return engine.Receipt{}, err
	}
	e.settle(b)
	return engine.TaskReceipt(b.head), nil
}

// Signal 在一个事务内投递取消、暂停、恢复或外部唤醒，返回处理后的回执。
// Task 已结束时返回当前状态的回执，不报错；控制事件不满足前提时返回 ErrConflict / ErrInvalid，Task 照常执行。
// 取消后本进程内执行中的节点立即中断，其他进程的在下次续租时中断。
func (e *Engine) Signal(ctx context.Context, taskID string, sig engine.Signal) (engine.Receipt, error) {
	if err := e.admit(ctx); err != nil {
		return engine.Receipt{}, err
	}
	defer e.wg.Done()
	ev, err := kernel.SignalEvent(sig)
	if err != nil {
		return engine.Receipt{}, err
	}
	// 外部控制事件没有本地执行快照，直接在锁内获取完整 Task。
	b, err := e.event(ctx, taskID, writeRequest{ev: ev})
	if err != nil {
		return engine.Receipt{}, err
	}
	e.settle(b)
	return engine.TaskReceipt(b.head), nil
}

// Snapshot 读取最新快照。
func (e *Engine) Snapshot(ctx context.Context, taskID string) (engine.TaskSnapshot, error) {
	snap, err := engine.LoadSnapshot(e.cfg.DB.WithContext(ctx), taskID)
	return engine.ForEngine(engine.KindDurable, taskID, snap, err)
}

// List 列出本引擎的根 Task。
func (e *Engine) List(ctx context.Context, q engine.ListQuery) ([]engine.TaskSummary, error) {
	return engine.ListTasks(e.cfg.DB.WithContext(ctx), engine.KindDurable, q)
}

// Watch 订阅 Task 快照：按 PollInterval 轮询，指纹（含写回计数 Version）变化时推送完整快照，终态后关闭 channel。
func (e *Engine) Watch(ctx context.Context, taskID string) (<-chan engine.TaskSnapshot, error) {
	owned, err := engine.Owns(e.cfg.DB.WithContext(ctx), engine.KindDurable, taskID)
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, engine.NotFoundTask(taskID)
	}
	return engine.PollWatch(ctx, e.opt.PollInterval, func(ctx context.Context) (engine.TaskSnapshot, error) {
		return e.Snapshot(ctx, taskID)
	}), nil
}

// StopScheduling 单向停止新领取、接力及恢复扫描，不等待在途执行结束。
// 供 Runtime 在排空请求前调用，可重复调用；仍接受写入且维持在途节点的续租，最终须调用 Close。
func (e *Engine) StopScheduling() { e.cancelStop() }

// Close 停止新领取、接力和恢复扫描，交还未开始的 Run，等待执行中的节点和已接纳的写入完成。
// 任一调用方超时都会中断仍在执行的节点，未完成的 RUNNING Run 由租约恢复处理。
// 多次调用共享同一个完成信号；超时返回后可以再次调用 Close 等待实际退出。
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closeDone == nil {
		// 与 admit 共用互斥锁，确保 Wait 开始后不会再登记新的 Start 或 Signal。
		e.closeDone = make(chan struct{})
		// 已到期的关闭没有交接时间，直接由租约恢复，不能再启动新的写入。
		if ctx.Err() != nil {
			e.cancelLife()
		}
		e.StopScheduling()
		go func() {
			e.wg.Wait()
			e.cancelLife()
			close(e.closeDone)
		}()
	}
	done := e.closeDone
	e.mu.Unlock()

	// 已完全退出时重复关闭直接成功，即使调用方传入的上下文已到期。
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		e.cancelLife()
		return ctx.Err()
	}
}
