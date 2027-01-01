package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/kernel"
	"gorm.io/gorm"
)

// 本文件定义 durable 引擎的表行结构与写回事务（设计文档 8.4）：
//   - DurableTask / DurableRun 内嵌 engine.Task / engine.Run，并附加上本引擎私有的调度与持久化列；
//   - 一次写回 = 锁 Task 行 → 读取该 Task 的全部 Run 并按 Awaited 构造等待视图 → 决定事件 → Apply → 写回 → 提交；
//   - 等待关系只记在子 Task 行上：子 Task 的 Awaited 表示父 Run 仍在等待它（loadAwaiting 构造成
//     Env.Awaiting 传给 Apply，writeChanges 按 Changes.Released 清除），父子关系由子 Task 的
//     ParentTaskID / ParentRunID / Slot 记录；
//   - 写回已有 Run 的条件为读取时的 Status 与 LeaseToken（领取不锁 Task 行，可能与写回并发）；
//     任何一行没有命中就回滚并重做整个事务（重新读取、重新 Apply），见设计文档 8.4、迁移计划第 33 条；
//   - StartChild 在同一事务内插入子 Task 并对它应用 Started；
//   - NotifyParent / CancelChild 在提交后各自用独立事务投递到目标 Task（设计文档 8.5）；
//   - 事务内不调用任何业务应用代码：Apply 不做 IO，Observer 回调记入 batch、提交后调用（notify）；
//     Apply 缺少按 GraphID 引用的子图时在 Changes.NeedGraphs 中返回，txn 回滚后在事务外加载、再重做整个事务。

// DurableTask 是 durable 引擎在 tb_graph_task 表上的行结构：内嵌语义模型 engine.Task，并加上 Awaited 列。
//
// Awaited 表示父 Run 仍在等待本子 Task 的结果（「已结束」与「父 Run 已收到」是两件事，前者看 Status，后者看它）：
// 子 Task 插入时为 true；父 Task 的写回事务在父 Run 收到结果、或放弃等待（取消、any 汇合落选、父 Task 结束）时
// 置为 false。durable 在写回父 Task 前据此构造等待视图（Env.Awaiting），恢复扫描据此补发 ChildDone 与 Cancel。
//
// IdxTaskAwaited（Awaited, Status）服务于 durable 恢复扫描的两项查询：已结束且仍被等待的子 Task（补发 ChildDone）、
// 未结束且不再被等待的子 Task（补发 Cancel）。IdxTaskParent 以 ParentTaskID、Awaited 定位仍在等待的子任务。
//
// DurableTask is the durable table row for tb_graph_task, embedding engine.Task with Awaited.
type DurableTask struct {
	engine.Task `gorm:"embedded"`
	Awaited     bool `gorm:"column:Awaited;index:IdxTaskParent,priority:2"`
}

// TableName 固定表名。
func (DurableTask) TableName() string { return "tb_graph_task" }

// DurableRun 是 durable 引擎在 tb_graph_run 表上的行结构（设计文档 8.2–8.4）：
// 内嵌语义模型 engine.Run，并加上租约、失联次数与已保存的活动结果列。
//
// DurableRun is the durable table row for tb_graph_run, embedding engine.Run with scheduling columns.
type DurableRun struct {
	engine.Run `gorm:"embedded"`
	// LeaseUntil 是租约到期时刻（Unix 毫秒），只在 RUNNING 时非零；过期后由恢复扫描回收。
	LeaseUntil int64 `gorm:"column:LeaseUntil"`
	// LeaseToken 每次领取加 1，只由领取修改；续租与写回都要求令牌一致，不一致说明租约已被收回，结果丢弃。
	// 与业务重试次数 Attempt 无关。
	LeaseToken int64 `gorm:"column:LeaseToken"`
	// LostCount 是同一次执行（Seq、Attempt 不变）中执行器失联（租约过期被回收）的次数。
	// 回收时加 1、Run 回到 PENDING 重新领取，不消耗 Attempt；超过上限时 durable 以执行失败交给内核。
	// Run 的 Seq 或 Attempt 变化（进入新节点、业务重试）时由写回清零。
	LostCount int `gorm:"column:LostCount"`
	// Result 是活动节点已执行完、尚未应用到 Task 的结果。worker 先用单行条件更新写入（不锁 Task 行），
	// 再在写回事务中应用；Run 离开 RUNNING 时清空。写回失败或进程在两步之间退出时，恢复扫描在租约过期后
	// 直接应用它，不重新执行节点。
	Result *RunResult `gorm:"column:Result;serializer:graphjson"`
}

// TableName 固定表名。
func (DurableRun) TableName() string { return "tb_graph_run" }

// RunResult 是 DurableRun.Result 的内容：一次活动节点执行（Seq、Attempt 标识）的输出或错误。
// Output 是 node.NodeOutput 的 JSON，写入前已确认可以序列化；Error 非空表示执行失败。
//
// RunResult is one activity execution's output or error, keyed by Seq and Attempt.
type RunResult struct {
	Seq     int64           `json:"Seq"`
	Attempt int             `json:"Attempt"`
	Output  json.RawMessage `json:"Output,omitempty"`
	Error   string          `json:"Error,omitempty"`
}

// taskIndex 与 runIndex 仅用于建表时声明跨越公共语义列与 durable 私有列的组合索引，
// 使 engine 包的公共模型无需感知 durable 的索引。
type taskIndex struct {
	Awaited bool             `gorm:"column:Awaited;index:IdxTaskAwaited,priority:1"`
	Status  graph.StatusCode `gorm:"column:Status;size:16;index:IdxTaskAwaited,priority:2"`
}

func (taskIndex) TableName() string { return "tb_graph_task" }

type runIndex struct {
	EngineKind  string           `gorm:"column:EngineKind;size:32;index:IdxRunClaim,priority:1;index:IdxRunLease,priority:1"`
	Status      graph.StatusCode `gorm:"column:Status;size:16;index:IdxRunClaim,priority:2;index:IdxRunLease,priority:2"`
	AvailableAt int64            `gorm:"column:AvailableAt;index:IdxRunClaim,priority:3"`
	LeaseUntil  int64            `gorm:"column:LeaseUntil;index:IdxRunLease,priority:3"`
}

func (runIndex) TableName() string { return "tb_graph_run" }

// Migrate 显式建立或升级执行表、租约列及组合索引，仅供独立迁移程序和测试建库使用。
// Build 和 With 不调用它，调用方负责在部署前串行执行。
func Migrate(ctx context.Context, db *gorm.DB) error {
	db = db.WithContext(ctx)
	// 在支持事务型 DDL 的数据库中，表和索引一起提交或回滚。
	switch db.Dialector.Name() {
	case "sqlite", "postgres":
		return db.Transaction(migrateTables)
	default:
		return migrateTables(db)
	}
}

// migrateTables 在同一个迁移上下文内检查公共列、durable 策略列和跨模型索引。
func migrateTables(gdb *gorm.DB) error {
	if err := gdb.AutoMigrate(&DurableTask{}, &DurableRun{}); err != nil {
		return fmt.Errorf("graph runtime: migrate durable tables: %w", err)
	}
	m := gdb.Migrator()
	if !m.HasIndex(&taskIndex{}, "IdxTaskAwaited") {
		if err := m.CreateIndex(&taskIndex{}, "IdxTaskAwaited"); err != nil {
			return fmt.Errorf("graph runtime: create index IdxTaskAwaited: %w", err)
		}
	}
	for _, name := range []string{"IdxRunClaim", "IdxRunLease"} {
		if !m.HasIndex(&runIndex{}, name) {
			if err := m.CreateIndex(&runIndex{}, name); err != nil {
				return fmt.Errorf("graph runtime: create index %s: %w", name, err)
			}
		}
	}
	return nil
}

// errStale 表示写回依赖的领取、租约或结果已变化，需要重做事务。
var errStale = errors.New("durable: run changed concurrently")

// maxTxnAttempts 是一次写回在并发冲突（errStale、死锁、锁等待超时、SQLite busy）时的最多尝试次数。
const maxTxnAttempts = 9

// act 是在事务内锁住 Task 后决定的动作：应用事件 ev；或 fail 非空时按引擎发现的缺陷写入 kernel.Fail 的结果
// （例如活动节点无法准备调用）。两者都为空表示无需写回（如租约令牌已不一致）。
type act struct {
	ev   kernel.Event
	fail error
	// 仅在恢复扫描将失联判为活动失败时设置；普通失败、取消和落选不受此条件限制。
	lostRunID string
}

// writeRequest 描述一次写回的来源。worker 带领取身份和不可变快照；
// 控制与跨任务事件直接提供 ev，租约恢复则在锁内根据 Run 当前状态重新决定。
type writeRequest struct {
	snapshot *engine.Task
	owner    *job
	fail     error
	ev       kernel.Event
	expired  *expiredRun
	cutoff   int64 // 本轮恢复扫描固定的租约截止时间（毫秒）
}

// action 在读取全部 Run 后复核执行权。没有执行权的 worker 不能代为应用其他结果。
func (w writeRequest) action(runs map[string]*DurableRun) act {
	switch {
	case w.expired != nil:
		return w.expired.action(runs[w.expired.RunID], w.cutoff)
	case w.owner == nil:
		return act{ev: w.ev}
	case !w.owner.owns(runs[w.owner.RunID]):
		return act{}
	case w.fail != nil:
		return act{fail: w.fail}
	default:
		return savedResults(w.owner, runs)
	}
}

// batch 汇总一个事务写入的内容，提交后用于通知、中断本地执行、唤醒调度器与跨 Task 投递。
type batch struct {
	head  *engine.Task     // 事务目标 Task 写回后的状态（无改动时为读取时的状态），用于回执
	tasks []string         // 写入过的 TaskID（含同一事务内发起的子 Task）
	runs  []DurableRun     // 写入过的 Run 行（含租约令牌）
	after []kernel.Command // 提交后投递的 NotifyParent / CancelChild
	fails []error          // 写入 kernel.Fail 结果的原因；提交后才上报 Observer，回滚重做时随 batch 丢弃，不重复上报
	// graphs 是本次写回已加载的子图（GraphID → 加载结果），作为 kernel.Env.Graphs 传给 Apply。
	// 同一次 txn 的各次重做共用它：已加载的子图不重复加载。
	graphs map[string]kernel.LoadedGraph
}

// txn 在事务内执行 fn；遇到 errStale 或可重试的数据库冲突时回滚并重做，每次重做使用新的 batch。
// Apply 报告缺少子图（Changes.NeedGraphs，由 applyIn 包装为 *kernel.NeedGraph 触发回滚）时同样回滚，
// 在事务之外用 engine.LoadGraphs 加载后重做；加载不计入冲突重试次数，每次至少加载一个新的子图，因此重做次数有界。
func (e *Engine) txn(ctx context.Context, fn func(tx *gorm.DB, b *batch) error) (*batch, error) {
	graphs := map[string]kernel.LoadedGraph{}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b := &batch{graphs: graphs}
		err := e.cfg.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return fn(tx, b) })
		if err == nil {
			return b, nil
		}
		if ids, ok := kernel.AsNeedGraph(err); ok {
			if err := engine.LoadGraphs(ctx, e.cfg.ResolveGraph, ids, graphs); err != nil {
				return nil, err
			}
			attempt--
			continue
		}
		if !(errors.Is(err, errStale) || engine.Retryable(err)) || attempt >= maxTxnAttempts {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(2<<attempt) * time.Millisecond):
		}
	}
}

// event 对已存在的 Task 执行一次写回，每次事务重试都重新校验令牌与结果。
// Task 不存在或不属于本引擎时返回 ErrNotFound；Apply 的拒绝类错误原样返回且不写入任何改动。
func (e *Engine) event(ctx context.Context, taskID string, req writeRequest) (*batch, error) {
	return e.txn(ctx, func(tx *gorm.DB, b *batch) error {
		t, err := readTask(engine.Locking(tx), taskID, req.snapshot)
		if err != nil {
			return err
		}
		b.head = t
		if graph.IsTerminal(t.Status) {
			return nil
		}
		// 有其他写回时，本次结果可能已被同批提交。先按主键确认，避免每个
		// 排队的 worker 再读取整组 Run。独立任务和无竞争的接力不增加查询。
		if owner := req.owner; owner != nil && req.snapshot != nil && req.snapshot.Version != t.Version {
			var n int64
			if err := tx.Model(&DurableRun{}).Where(map[string]any{
				"RunID": owner.RunID, "Status": graph.RUNNING, "LeaseToken": owner.LeaseToken,
			}).Count(&n).Error; err != nil || n == 0 {
				return err
			}
		}
		// 内核自行决定遍历顺序，避免 MySQL 为满足 RunID 排序而扫描主键。
		var rows []DurableRun
		if err := tx.Where(map[string]any{"TaskID": taskID}).Find(&rows).Error; err != nil {
			return err
		}
		// 决策和条件写回复用同一份旧行索引，避免再次复制所有 DurableRun。
		byID := make(map[string]*DurableRun, len(rows))
		runs := make([]*engine.Run, len(rows))
		for i := range rows {
			byID[rows[i].RunID] = &rows[i]
			runs[i] = &rows[i].Run
		}
		a := req.action(byID)
		if a.ev == nil && a.fail == nil {
			return nil
		}
		return e.applyIn(tx, t, runs, byID, a, b)
	})
}

// loadAwaiting 只为等待子任务的 Run 构造 RunID → Slot → TaskID。
// 先登记有效父 Run，既可跳过无子任务的查询，也不会把已解除的等待关系重新交给内核。
func loadAwaiting(db *gorm.DB, taskID string, runs []*engine.Run) (map[string]map[string]string, error) {
	var waiting map[string]map[string]string
	for _, r := range runs {
		if r.Status != graph.WAITING || r.WaitReason != engine.WaitSubgraph {
			continue
		}
		if waiting == nil {
			waiting = make(map[string]map[string]string)
		}
		waiting[r.RunID] = make(map[string]string)
	}
	if waiting == nil {
		return nil, nil
	}
	// Map 可能同时等待大量子任务，只给查询结果分配这三列的空间。
	var children []struct {
		TaskID      string `gorm:"column:TaskID"`
		ParentRunID string `gorm:"column:ParentRunID"`
		Slot        string `gorm:"column:Slot"`
	}
	if err := db.Model(&DurableTask{}).Select("TaskID", "ParentRunID", "Slot").
		Where(map[string]any{"ParentTaskID": taskID, "Awaited": true}).Find(&children).Error; err != nil {
		return nil, err
	}
	for _, c := range children {
		if slots := waiting[c.ParentRunID]; slots != nil {
			slots[c.Slot] = c.TaskID
		}
	}
	return waiting, nil
}

// readTask 只复用创建时固定的图和输入；同一图的不同 Task（包括 Map 子任务）不能共享。
// 每次用新的 Task 接收查询结果，避免 Pause、Resume、取消和其他分支更新被旧值覆盖。
// 是否加行锁由调用方决定：活动准备时普通读，event 写回时锁定读取。
func readTask(db *gorm.DB, taskID string, snapshot *engine.Task) (*engine.Task, error) {
	reuse := snapshot != nil && snapshot.TaskID == taskID
	if reuse {
		db = db.Omit("Graph", "Input")
	}
	t, err := engine.LoadTask(db, taskID, true)
	if err != nil {
		return nil, err
	}
	if t.EngineKind != engine.KindDurable {
		return nil, engine.NotFoundTask(taskID)
	}
	if reuse {
		t.Graph, t.Input = snapshot.Graph, snapshot.Input
	}
	return t, nil
}

// applyIn 在事务内推进 Task 并写回，回执和提交通知统一由 batch 保存。
// old 为 nil 表示 t 尚未写入（Start 或 StartChild）；已存在的 Task 即使没有 Run 也传入非 nil 索引。
// Apply 返回内核缺陷类错误时改为写入 kernel.Fail 的结果（设计文档 5.5），错误记入 b.fails、提交后上报；
// 拒绝类错误原样返回；Changes.NeedGraphs 非空时返回 *kernel.NeedGraph，由 txn 回滚并在事务外加载子图后重做。
// StartChild 在同一事务内递归处理；NotifyParent / CancelChild 记入 b.after，提交后投递。
func (e *Engine) applyIn(tx *gorm.DB, t *engine.Task, runs []*engine.Run, old map[string]*DurableRun, a act, b *batch) error {
	env := kernel.Env{Now: e.cfg.Now(), Graphs: b.graphs}
	// Start 的 runs 为空，不会查库。失败时也需要等待视图才能取消所有在途子任务。
	var err error
	env.Awaiting, err = loadAwaiting(tx, t.TaskID, runs)
	if err != nil {
		return err
	}
	var ch kernel.Changes
	var cmds []kernel.Command
	if a.fail == nil {
		ch, cmds, a.fail = kernel.Apply(e.cfg.Nodes, t, runs, a.ev, env)
		// 附带的结果可能依赖未加载的子图或触发内核错误。退回首条独立处理，
		// 避免它被其他分支阻塞或被错误判为失败；其余 Result 仍由原 worker 或恢复扫描处理。
		if group, ok := a.ev.(kernel.ActivityBatch); ok && (a.fail != nil || len(ch.NeedGraphs) != 0) {
			a.ev = group[0]
			ch, cmds, a.fail = kernel.Apply(e.cfg.Nodes, t, runs, a.ev, env)
		}
		if a.fail != nil && kernel.IsRejection(a.fail) {
			return a.fail
		}
		if len(ch.NeedGraphs) > 0 {
			return &kernel.NeedGraph{GraphIDs: ch.NeedGraphs}
		}
	}
	// 准备活动失败和内核缺陷统一结束 Task；拒绝与缺图已在上面返回，不产生变更。
	if a.fail != nil {
		b.fails = append(b.fails, fmt.Errorf("durable: task %s: %w", t.TaskID, a.fail))
		ch, cmds = kernel.Fail(t, runs, a.fail, env)
	}
	// 内核保证有改动就有 Task。重复或过期事件保留 event 中读取的回执。
	if ch.Task == nil {
		return nil
	}
	if err := b.writeChanges(tx, old, ch, a); err != nil {
		return err
	}
	if b.head == nil || b.head.TaskID == t.TaskID {
		b.head = ch.Task
	}
	// 批量写回只提交一次，但每条有效结果仍有一个版本号和一次提交后通知。
	for i := t.Version; i < ch.Task.Version; i++ {
		b.tasks = append(b.tasks, t.TaskID)
	}
	for _, cmd := range cmds {
		switch cmd := cmd.(type) {
		case kernel.StartChild:
			if err := e.applyIn(tx, cmd.Task, nil, nil, act{ev: kernel.Started{}}, b); err != nil {
				return err
			}
		case kernel.NotifyParent, kernel.CancelChild:
			b.after = append(b.after, cmd)
		}
	}
	return nil
}

// insertRuns 在已有写回事务内分批插入连续的新分支。SQLite 按 999 个参数的保守限制选取
// 32 行；MySQL 等方言最多 200 行，长字段由驱动分包。尊重应用为大载荷设置的更小批次。
func insertRuns(tx *gorm.DB, rows []DurableRun) error {
	if len(rows) == 1 {
		return tx.Create(&rows[0]).Error
	}
	size := 200
	if tx.Dialector.Name() == "sqlite" {
		size = 32
	}
	if tx.CreateBatchSize > 0 {
		size = min(size, tx.CreateBatchSize)
	}
	// 已由 txn 统一提交或回滚，分批不另建事务或保存点。
	return tx.Session(&gorm.Session{SkipDefaultTransaction: true}).CreateInBatches(&rows, size).Error
}

// writeChanges 在事务的通知切片上直接构造新行，保留变更顺序。回滚时整个 batch 丢弃。
func (b *batch) writeChanges(tx *gorm.DB, old map[string]*DurableRun, ch kernel.Changes, a act) error {
	b.runs = slices.Grow(b.runs, len(ch.Runs))
	for i := 0; i < len(ch.Runs); {
		r := ch.Runs[i]
		if prev := old[r.RunID]; prev != nil {
			row := *prev
			row.Run = *r
			if err := updateRun(tx, prev, &row, r.RunID == a.lostRunID); err != nil {
				return err
			}
			b.runs = append(b.runs, row)
			i++
			continue
		}
		// 只合并连续的新分支，保证接力选择不变。
		start := len(b.runs)
		for i < len(ch.Runs) && old[ch.Runs[i].RunID] == nil {
			b.runs = append(b.runs, DurableRun{Run: *ch.Runs[i]})
			i++
		}
		if err := insertRuns(tx, b.runs[start:]); err != nil {
			return err
		}
	}
	if len(ch.Released) > 0 {
		// 子 Task 行的锁在父 Task 行之后获取，与全局「先父后子」的加锁顺序一致。
		if err := tx.Model(&DurableTask{}).Where(map[string]any{"TaskID": ch.Released}).
			Update("Awaited", false).Error; err != nil {
			return err
		}
	}
	if old == nil {
		// 子 Task 由父 Run 发起，插入时父 Run 正在等待它的结果。
		return tx.Create(&DurableTask{Task: *ch.Task, Awaited: ch.Task.ParentRunID != ""}).Error
	}
	// 只有 Resume 能替换调试选项，Pause 仅修改暂停标记；普通推进不重复编码 Policy。
	switch a.ev.(type) {
	case kernel.Resume:
	case kernel.Pause:
		tx = tx.Omit("Policy")
	default:
		tx = tx.Omit("Policy", "Paused")
	}
	return engine.UpdateTask(tx, ch.Task)
}

// updateRun 只更新仍由原租约持有的 Run。领取、续租和结果落盘均不锁 Task。
func updateRun(tx *gorm.DB, prev, row *DurableRun, lost bool) error {
	if row.Seq != prev.Seq || row.Attempt != prev.Attempt {
		row.LostCount = 0 // 失联次数只属于当前节点的本次尝试。
	}
	update := tx.Model(row).Where(map[string]any{"Status": prev.Status, "LeaseToken": prev.LeaseToken})
	if lost {
		// 失联判定只在租约未续期且仍无结果时成立。
		update = update.Where(map[string]any{"LeaseUntil": prev.LeaseUntil, "Result": nil})
	}
	if row.Status == graph.RUNNING {
		// 提前唤醒仅修改事件记录，不能覆盖并发续租和新保存的结果。
		update = update.Select("State")
	} else {
		row.LeaseUntil, row.Result = 0, nil
		update = update.Select("*").Omit("RunID", "CreatedAt")
	}
	res := update.Updates(row)
	if res.Error != nil || res.RowsAffected != 0 {
		return res.Error
	}
	if lost {
		return errStale // 失联一定会改变状态，零行只能是并发冲突。
	}
	// MySQL 同值更新也可能返回零行。加锁重读以绕过 REPEATABLE READ 的旧快照。
	var cur DurableRun
	if err := engine.Locking(tx).Select("Status", "LeaseToken").Where(map[string]any{"RunID": row.RunID}).Take(&cur).Error; err != nil {
		return err
	}
	if cur.Status != prev.Status || cur.LeaseToken != prev.LeaseToken {
		return errStale
	}
	return nil
}

// settle 在事务提交后处理：notify，然后投递跨 Task 动作。
func (e *Engine) settle(b *batch) {
	e.notify(b)
	e.deliver(b.after)
}

// notify 用于不直接接力的提交。只要有一条已到期的 PENDING Run 就通知一次调度器。
func (e *Engine) notify(b *batch) {
	if first, _ := e.notifyLocal(b); first != nil {
		e.kickDispatcher()
	}
}

// notifyLocal 通知 Observer，并按 (RunID, LeaseToken) 中断本地失去执行权的节点。
// 返回首条到期记录及是否还有其他到期记录，由调用方决定直接接力还是通知调度器。
// 即使已经找到候选也要遍历全部变更，不能遗漏同批的取消和汇合落选。
func (e *Engine) notifyLocal(b *batch) (first *DurableRun, more bool) {
	for _, err := range b.fails {
		e.cfg.Fail(err)
	}
	for _, id := range b.tasks {
		e.cfg.Changed(id)
	}
	now := e.cfg.Now().UnixMilli()
	for i := range b.runs {
		r := &b.runs[i]
		if r.Status == graph.RUNNING {
			continue
		}
		// 未到期的重试保留给后续轮询，不能直接接力。
		if r.Status == graph.PENDING && r.AvailableAt <= now {
			if first == nil {
				first = r
			} else {
				more = true
			}
		}
		e.interruptLocal(r.RunID, r.LeaseToken)
	}
	return first, more
}

// deliver 依次把 NotifyParent / CancelChild 投递到目标 Task，每个一个独立事务（设计文档 8.5）；
// 投递产生的跨 Task 动作继续排队。两者都是幂等的：父 Run 只接收仍在等待列表中的子任务结果，已结束的 Task 忽略 Cancel。
// 投递失败只上报 Observer，由恢复扫描根据状态补发。
// 正常关闭时完成在途投递，避免父任务等待恢复扫描。关闭超时（life 已取消）后不再投递剩余命令；
// 未投递的命令与进程在提交后退出的情况相同，由恢复扫描补发（设计文档 8.5）。
func (e *Engine) deliver(cmds []kernel.Command) {
	queue := append([]kernel.Command(nil), cmds...)
	for len(queue) > 0 && e.life.Err() == nil {
		cmd := queue[0]
		queue = queue[1:]
		if drop := e.drop.Load(); drop != nil && (*drop)(cmd) {
			continue
		}
		var target string
		var ev kernel.Event
		switch cmd := cmd.(type) {
		case kernel.NotifyParent:
			target, ev = cmd.ParentTaskID, cmd.Event
		case kernel.CancelChild:
			target, ev = cmd.ChildTaskID, kernel.Cancel{Reason: kernel.CancelChildReason}
		default:
			continue
		}
		b, err := e.post(target, ev)
		if err != nil {
			if !errors.Is(err, engine.ErrNotFound) {
				e.cfg.Fail(fmt.Errorf("durable: deliver %T to task %s: %w", cmd, target, err))
			}
			continue
		}
		e.notify(b)
		queue = append(queue, b.after...)
	}
}

// post 在独立事务内把事件应用到目标 Task。
func (e *Engine) post(taskID string, ev kernel.Event) (*batch, error) {
	// 跨 Task 投递不沿用来源任务的快照。
	return e.event(context.Background(), taskID, writeRequest{ev: ev})
}
