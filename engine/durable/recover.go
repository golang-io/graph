package durable

import (
	"context"
	"fmt"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/internal/jsonx"
	"gorm.io/gorm/clause"
)

// 恢复扫描（设计文档 8.4、8.5）：由 recovery_loop.go 分页调度。不需要额外的消息表，全部根据状态判断：
//   - 租约过期的 RUNNING Run：没有保存结果的视为执行器失联，单行条件更新放回 PENDING（LostCount 加 1、
//     Attempt 不变，不经过内核）；已保存结果（DurableRun.Result，worker 写回失败或在保存结果后退出）的锁 Task 后应用该结果；
//     失联超过 MaxLost 次的锁 Task 后以执行失败（ActivityDone）交给内核；
//   - 子 Task 已结束、父 Run 仍在等待它（Awaited 为 true）：补发 ChildDone（提交后、投递 NotifyParent 前进程退出）；
//   - 子 Task 未结束、父 Run 已不再等待它（Awaited 为 false）：补发 Cancel（提交后、投递 CancelChild 前进程退出）；
//     两项都只查询 tb_graph_task，父子之间的等待关系只由子 Task 的 Awaited 表示。
// 补发与正常投递可能重复，两者都是幂等的；ChildDone 给正常投递保留一个扫描周期。

// wakeDue 复用 IdxRunClaim 的时间范围和恢复周期，排除无期限等待。
// 只读取已到期的调度记录；同一 Task 的到期分支在一次写回事务中统一复核。
func (e *Engine) wakeDue(s *recoveryScan) (string, error) {
	var ids []string
	err := e.candidates(s, "TaskID").Model(&DurableRun{}).Distinct("TaskID").
		Where(map[string]any{"EngineKind": engine.KindDurable, "Status": graph.WAITING, "WaitReason": engine.WaitExternal}).
		Where(clause.Gt{Column: engine.Col("AvailableAt"), Value: 0}).
		Where(clause.Lte{Column: engine.Col("AvailableAt"), Value: s.cutoff.UnixMilli()}).
		Pluck("TaskID", &ids).Error
	if err != nil {
		return "", err
	}
	return processPage(e, s, ids, func(id string) (string, error) {
		return id, e.keep(e.post(id, kernel.WakeDue{}))
	}), nil
}

// stopping 报告引擎是否正在关闭；恢复扫描据此提前结束。
func (e *Engine) stopping() bool { return e.stop.Err() != nil }

// MaxLost 是同一次执行（Seq、Attempt 不变）允许的执行器失联次数。失联（租约过期且没有保存结果）时 Run 放回 PENDING
// 重新执行，不消耗 Attempt；第 MaxLost+1 次失联时按执行失败（"executor lost N times"）交给内核，
// 由节点的业务重试策略决定重试或失败，防止反复导致进程退出的节点无限重新执行。
const MaxLost = 3

// expiredRun 是恢复扫描读取的租约过期 Run：RunID、TaskID 与当前持有者的令牌（同 job），LostCount 是已失联次数。
// 字段逐个声明而不内嵌 job：GORM 不读写未导出的内嵌结构体。
type expiredRun struct {
	RunID      string `gorm:"column:RunID"`
	TaskID     string `gorm:"column:TaskID"`
	LeaseToken int64  `gorm:"column:LeaseToken"`
	LostCount  int    `gorm:"column:LostCount"`
	HasResult  bool   `gorm:"column:HasResult"` // 只用于选择回收路径，结果内容在锁定 Task 后重读
}

// reclaimExpired 回收租约已过期的 Run，按以下顺序处理每一行：
//   - 没有保存结果且未超过失联上限：requeue 用单行条件更新放回 PENDING（LostCount 加 1），不锁 Task 行、不经过内核；
//   - 否则锁 Task 行写回：已保存结果的直接应用（节点不重新执行）；失联超过上限的以执行失败交给内核。
//
// 旧 worker 之后的续租、保存结果与写回都因 Status 或令牌不一致失败，结果丢弃。
func (e *Engine) reclaimExpired(s *recoveryScan) (string, error) {
	now := s.cutoff.UnixMilli()
	var expired []expiredRun
	// 只投影 NULL 判定，不在整页扫描时加载或解码结果。大驼峰列名按方言引用。
	quote := e.cfg.DB.Statement.Quote
	hasResult := "(" + quote("Result") + " IS NOT NULL) AS " + quote("HasResult")
	err := e.candidates(s, "RunID").Model(&DurableRun{}).Select("RunID", "TaskID", "LeaseToken", "LostCount", hasResult).
		Where(map[string]any{"EngineKind": engine.KindDurable, "Status": graph.RUNNING}).
		Where(clause.Lt{Column: engine.Col("LeaseUntil"), Value: now}).Find(&expired).Error
	if err != nil {
		return "", err
	}
	return processPage(e, s, expired, func(x expiredRun) (string, error) {
		if !x.HasResult && x.LostCount < MaxLost {
			// 竞争失败不再锁 Task 或读取全部 Run。若旧 worker 恰好保存了结果，
			// CAS 的 Result IS NULL 条件会保护它，下次扫描再按已保存结果处理。
			return x.RunID, e.requeue(x, now)
		}
		return x.RunID, e.keep(e.event(context.Background(), x.TaskID, writeRequest{expired: &x, cutoff: now}))
	}), nil
}

// action 在每次事务重试时复核候选。续租或换令牌后不再回收，已保存的结果优先于失联判定。
func (x expiredRun) action(r *DurableRun, cutoff int64) act {
	if r == nil || r.Status != graph.RUNNING || r.LeaseToken != x.LeaseToken || r.LeaseUntil >= cutoff {
		return act{}
	}
	if r.Result != nil {
		return act{ev: doneOf(r)}
	}
	if r.LostCount < MaxLost {
		return act{}
	}
	// 失联失败写入时还须原子复核租约和空结果，见 updateRun。
	return act{lostRunID: r.RunID, ev: kernel.ActivityDone{
		RunID: r.RunID, Seq: r.Seq, Attempt: r.Attempt,
		Err: fmt.Errorf("executor lost %d times", r.LostCount+1),
	}}
}

// requeue 把执行器失联的 Run 放回 PENDING 立即可领取：LostCount 加 1，清除租约到期时刻，Seq、Attempt 不变，
// 重新执行时幂等键相同（设计文档 8.3）。这是调度动作，不改变图语义，因此只做单行条件更新，不锁 Task 行、不调用 Apply。
// 条件为读取时的状态：仍为 RUNNING、令牌与失联次数未变、租约仍已过期、没有保存结果（有结果时应当应用它）。
// 未命中或遇到可重试锁冲突时结束本次处理；只有实际修改记录的实例发送通知。
//
// requeue puts a run whose executor was lost back to PENDING without touching the task row.
func (e *Engine) requeue(x expiredRun, now int64) error {
	res := e.cfg.DB.Model(&DurableRun{}).
		Where(map[string]any{"RunID": x.RunID, "Status": graph.RUNNING, "LeaseToken": x.LeaseToken,
			"LostCount": x.LostCount, "Result": nil}).
		Where(clause.Lt{Column: engine.Col("LeaseUntil"), Value: now}).
		Updates(map[string]any{"Status": graph.PENDING, "AvailableAt": now, "LeaseUntil": 0, "LostCount": x.LostCount + 1})
	if engine.Retryable(res.Error) {
		return nil
	}
	if res.Error != nil || res.RowsAffected != 1 {
		return res.Error
	}
	// 万一原执行仍在本进程内运行（续租失败但尚未结束），立即中断；它之后的保存结果与写回会因 Status 不一致而丢弃。
	e.interruptLocal(x.RunID, x.LeaseToken)
	e.cfg.Changed(x.TaskID)
	// 重新入队时 AvailableAt 已设为 now，同轮回收的多个 Run 可以共用一次通知。
	e.kickDispatcher()
	return nil
}

// redeliverChildDone 对已结束、父 Run 仍在等待（Awaited 为 true）的子 Task 补发 ChildDone 到父 Task。
// 子任务已结束，不需要等待执行租约到期；父 Run 收到结果的写回清除 Awaited，之后不再补发。
// 父 Run 已不再等待时内核忽略 ChildDone，重复补发没有副作用。
//
// redeliverChildDone re-posts ChildDone for finished children whose parent run still awaits them.
func (e *Engine) redeliverChildDone(s *recoveryScan) (string, error) {
	// 不直接扫描到 DurableTask：其 Output 序列化器会让一条损坏的 JSON 使整页查询失败。
	// 先读原始文本，再逐行使用与持久化层相同的解码规则，保留 int64 精度。
	type child struct {
		TaskID       string           `gorm:"column:TaskID"`
		ParentTaskID string           `gorm:"column:ParentTaskID"`
		ParentRunID  string           `gorm:"column:ParentRunID"`
		Slot         string           `gorm:"column:Slot"`
		Status       graph.StatusCode `gorm:"column:Status"`
		Output       []byte           `gorm:"column:Output"`
		Error        string           `gorm:"column:Error"`
	}
	var children []child
	err := e.candidates(s, "TaskID").Model(&DurableTask{}).
		Select("TaskID", "ParentTaskID", "ParentRunID", "Slot", "Status", "Output", "Error").
		Where(map[string]any{"EngineKind": engine.KindDurable, "Awaited": true}).
		Where(engine.StatusIn(graph.SUCCEEDED, graph.FAILED, graph.CANCELED)).
		Where(clause.Lt{Column: engine.Col("FinishedAt"), Value: s.cutoff.Add(-e.opt.RecoveryInterval)}).
		Find(&children).Error
	if err != nil {
		return "", err
	}
	return processPage(e, s, children, func(c child) (string, error) {
		ev := kernel.ChildDone{
			RunID: c.ParentRunID, Slot: c.Slot, ChildTaskID: c.TaskID, Status: c.Status, Error: c.Error,
		}
		if len(c.Output) > 0 {
			if err := jsonx.DecodeStored(c.Output, &ev.Output); err != nil {
				return c.TaskID, fmt.Errorf("%w: decode child Output: %v", engine.ErrCorrupt, err)
			}
		}
		return c.TaskID, e.keep(e.post(c.ParentTaskID, ev))
	}), nil
}

// redeliverCancel 对未结束、父 Run 已不再等待（Awaited 为 false）的子 Task 补发 Cancel。
// 父 Run 在子 Task 未结束时放弃等待（any 汇合落选、父 Task 取消或结束，设计文档 5.4）的写回同时清除 Awaited 并输出 CancelChild，
// 因此 Awaited 为 false 的未结束子 Task 就是 CancelChild 未送达的子 Task。已结束的 Task 忽略 Cancel，重复补发没有副作用。
//
// redeliverCancel re-posts Cancel for live children that their parent run no longer awaits.
func (e *Engine) redeliverCancel(s *recoveryScan) (string, error) {
	// 子任务同时填写两个父标识。按 ParentTaskID 非空范围排除根任务，允许使用
	// IdxTaskList 的前两列或 IdxTaskParent；同一父任务下仍需用 TaskID 继续翻页。
	type child struct {
		ParentTaskID string `gorm:"column:ParentTaskID"`
		TaskID       string `gorm:"column:TaskID"`
	}
	var children []child
	parent := engine.Col("ParentTaskID")
	q := e.recoveryQuery(s, "TaskID").Model(&DurableTask{}).Select("ParentTaskID", "TaskID").
		Where(map[string]any{"EngineKind": engine.KindDurable, "Awaited": false}).
		Where(clause.Neq{Column: engine.Col("ParentRunID"), Value: ""}).
		Where(engine.StatusIn(engine.Live...))
	if s.after == "" {
		q = q.Where(clause.Gt{Column: parent, Value: ""})
	} else {
		q = q.Where(clause.Or(
			clause.Gt{Column: parent, Value: s.parent},
			clause.And(clause.Eq{Column: parent, Value: s.parent}, clause.Gt{Column: engine.Col("TaskID"), Value: s.after}),
		))
	}
	if err := q.Order(engine.Asc("ParentTaskID")).Order(engine.Asc("TaskID")).Find(&children).Error; err != nil {
		return "", err
	}
	return processPage(e, s, children, func(c child) (string, error) {
		s.parent = c.ParentTaskID
		return c.TaskID, e.keep(e.post(c.TaskID, kernel.Cancel{Reason: parentEndedReason}))
	}), nil
}

// parentEndedReason 是恢复扫描补发 Cancel 的原因。
const parentEndedReason = "parent run no longer awaits"

// keep 仅在写回成功后继续投递，失败由 processPage 按候选主键单独报告。
func (e *Engine) keep(b *batch, err error) error {
	if err == nil {
		e.settle(b)
	}
	return err
}
