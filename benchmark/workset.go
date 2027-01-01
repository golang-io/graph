package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// checkScenario 禁止把在线窗口的累计提交数冒充同步积压，也不允许错误参数触发大规模写入。
func (c config) checkScenario() error {
	switch c.scenario {
	case "online":
		if c.branches != 0 || c.history != 0 || c.plan || c.large {
			return errors.New("online 不接受固定规模参数")
		}
		return nil
	case "backlog":
		if c.count < 1 || c.count > 1_000_000 || c.branches != 0 {
			return errors.New("backlog 需要 -count 1..1000000，不接受 -branches")
		}
	case "fork":
		// MySQL 首次领取在事务内等待放行，提交真实大图时至少还需要一条连接。
		if c.branches < 2 || c.branches > 100_000 || c.count != 0 || c.conns < 2 {
			return errors.New("fork 需要 -branches 2..100000、-conns >= 2，不接受 -count")
		}
	default:
		return fmt.Errorf("未知场景 %q", c.scenario)
	}
	if c.history < 0 || c.history > 10_000_000 || c.rate != 0 {
		return errors.New("固定规模需要 -history 0..10000000，不接受 -rate")
	}
	if !c.plan && !c.large && (int(c.count)+c.history > 100_000 || c.branches > 1000) {
		return errors.New("大规模测试需先核对资源预算，显式设置 -allow-large；可先用 -plan")
	}
	return nil
}

// planFields 只计算规模，不创建百万个对象。全量读取行次按未合并结果的逐条写回推算，
// 实际合并程度取决于 Task 锁内可见的已保存结果数，以 full_run_rows 为准。
func (c config) planFields() map[string]any {
	tasks, runs, activities := c.count, c.count, c.count
	if c.scenario == "fork" {
		tasks, runs, activities = 1, int64(c.branches+1), int64(c.branches)
	}
	return map[string]any{
		"event": "plan", "scenario": c.scenario, "tasks": tasks, "runs": runs, "activities": activities,
		"history_tasks": c.history, "history_runs": c.history, "max_workers": c.instances * c.workers,
		"max_connections": c.instances*c.conns + 2, "baseline_full_run_rows": activities * (runs / tasks),
	}
}

// workset 唯一标识一次固定规模验收。按稠密编号保存执行和提交标记，内存与目标规模线性相关，
// 不为每个 Task 创建 goroutine、计时器或完整快照。gate 关闭后图和分支身份只读。
type workset struct {
	config
	owner, prefix, parent string
	gate, done            chan struct{}
	start                 time.Time
	seen, committed       []bool
	branchRuns            []string
	executed, finished    int
	sql                   sqlMetrics
}

func newWorkset(c config, owner string) *workset {
	n := int(c.count) + c.branches
	w := &workset{config: c, owner: owner, prefix: strings.TrimPrefix(owner, "stress-")[:24],
		gate: make(chan struct{}), done: make(chan struct{}), seen: make([]bool, n), committed: make([]bool, n)}
	if c.scenario == "fork" {
		w.branchRuns = make([]string, n)
	}
	return w
}

// pair 使用本轮 UUID 前缀和连续尾号生成等长、可反查的主键。历史数据排在活动数据之前。
func (w *workset) pair(i int) (string, string) {
	return fmt.Sprintf("%s%012d", w.prefix, 2*i), fmt.Sprintf("%s%012d", w.prefix, 2*i+1)
}

func (w *workset) index(id string) (int, error) {
	tail, ok := strings.CutPrefix(id, w.prefix)
	n, err := strconv.Atoi(tail)
	i := n/2 - w.history
	if !ok || len(tail) != 12 || err != nil || n%2 != 0 || i < 0 || i >= len(w.seen) {
		return 0, fmt.Errorf("非本轮活动 Task %q", id)
	}
	return i, nil
}

// execute 在业务调用前校验 Task、Run、节点、访问序号和尝试次数；独立任务将实际 TaskID
// 与输入携带的 ID 分别送到 End，数据库核验时两者都必须等于该行主键。
func (w *workset) execute(m *monitor, op node.Executor, ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	key := in.Key
	var i int
	var err error
	valid := false
	if w.scenario == "fork" {
		i, err = enginetest.BranchIndex(in.NodeID, w.branches)
		valid = err == nil && key.TaskID == w.parent && key.Seq == 1 && w.branchRuns[i] == key.RunID
	} else if i, err = w.index(key.TaskID); err == nil {
		task, run := w.pair(w.history + i)
		valid = key.TaskID == task && key.RunID == run && key.Seq == 2 && in.NodeID == "work"
	}
	m.calls.Add(1)
	if !valid || key.Attempt != 1 {
		err := fmt.Errorf("错误执行: node=%s key=%+v", in.NodeID, key)
		m.EngineError(err)
		return node.NodeOutput{}, err
	}
	m.mu.Lock()
	if w.seen[i] {
		m.mu.Unlock()
		m.duplicates.Add(1)
		err := fmt.Errorf("重复执行 %s", key.IdempotencyKey())
		m.EngineError(err)
		return node.NodeOutput{}, err
	}
	w.seen[i] = true
	w.executed++
	m.queue.add(time.Since(w.start))
	m.mu.Unlock()
	out, err := op.Execute(ctx, in)
	if err != nil {
		m.EngineError(err)
	} else if w.scenario == "backlog" {
		out.Set = map[string]any{"v": key.TaskID}
	}
	return out, err
}

// changed 按已提交的活动结果计数，多个通知可对应同一次事务。分支共享 TaskID，不能把第一次变更当成终态；
// 最终结论必须同时通过调用身份、数据库逐行校验和汇合结果校验。
func (w *workset) changed(m *monitor, id string) {
	select {
	case <-w.gate:
	default:
		return // fork 的 Start 提交通知不属于活动结果
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if w.scenario == "backlog" {
		i, err := w.index(id)
		if err != nil || !w.seen[i] || w.committed[i] {
			m.EngineError(fmt.Errorf("错误或重复的提交回调 %s", id))
			return
		}
		w.committed[i] = true
	} else if id != w.parent || w.finished >= w.branches {
		m.EngineError(fmt.Errorf("意外的汇合提交通知 %s", id))
		return
	}
	w.finished++
	m.latency.add(time.Since(w.start))
	if w.finished == len(w.seen) {
		close(w.done)
	}
}

// seed 用真实内核创建单活动节点初态，只复用不变的图、策略及入口输出。
// 每批同时提交 Task/Run；历史行具有终态、输出与结束时间，不参与执行计数。
func (w *workset) seed(db *gorm.DB, reg *node.Registry, first, count int, history bool) error {
	if count == 0 {
		return nil
	}
	at, owner := time.Now().UTC(), w.owner
	if history {
		at, owner = at.Add(-24*time.Hour), w.owner+"-history"
	}
	g := enginetest.GI([]string{"id"}, []graph.Node{
		enginetest.N("work", enginetest.OpType, enginetest.OpInput{Set: map[string]any{"v": "ok"}, SleepMS: w.work.Milliseconds()}),
		enginetest.In(enginetest.N("finish", builtin.End, nil), map[string]graph.InputRef{
			"id": enginetest.R(graph.InputSource, "id"), "v": enginetest.R("work", "v"),
		}),
	}, enginetest.E("work", "finish"))
	env := kernel.Env{Now: at}
	t, err := kernel.NewTask(engine.KindDurable, engine.StartRequest{GraphID: owner, Graph: g, Input: map[string]any{"id": "seed"}}, reg, env)
	if err != nil {
		return err
	}
	ch, _, err := kernel.Apply(reg, t, nil, kernel.Started{}, env)
	if err != nil || len(ch.Runs) != 1 || ch.Runs[0].Status != graph.PENDING {
		return fmt.Errorf("预装模板无效: %v", err)
	}
	if history {
		r := ch.Runs[0]
		r.Status = graph.RUNNING
		ch, _, err = kernel.Apply(reg, ch.Task, ch.Runs, kernel.ActivityDone{RunID: r.RunID, Seq: r.Seq, Attempt: 1,
			Output: node.NodeOutput{Set: map[string]any{"v": "seed"}}}, env)
		if err != nil || ch.Task == nil || ch.Task.Status != graph.SUCCEEDED || len(ch.Runs) != 1 {
			return fmt.Errorf("历史模板无效: %v", err)
		}
	}
	for offset := 0; offset < count; offset += pageSize {
		n := min(pageSize, count-offset)
		tasks, runs := make([]durable.DurableTask, n), make([]durable.DurableRun, n)
		for j := range n {
			id, rid := w.pair(first + offset + j)
			task, run := *ch.Task, *ch.Runs[0]
			task.TaskID, task.TicketID, task.Input = id, id, map[string]any{"id": id}
			run.TaskID, run.RunID = id, rid
			if history {
				task.Output = map[string]any{"id": id, "v": id}
				run.Output, run.Outputs = task.Output, run.Outputs.Clone()
				run.Outputs["work"] = map[string]any{"v": id}
				runs[j].LeaseToken = 1
			}
			tasks[j].Task, runs[j].Run = task, run
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&tasks).Error; err != nil {
				return err
			}
			return tx.Create(&runs).Error
		}); err != nil {
			return err
		}
	}
	return nil
}
