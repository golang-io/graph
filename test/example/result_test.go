package example_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/kernel"
	"gorm.io/gorm"
)

// runExample 每轮使用唯一 TicketID。接管时先让原进程停在指定活动内，再启动接管实例，
// 保证后者在退出信号之前已经在线，不靠重启或推进测试时钟恢复。
func runExample(t *testing.T, c demoCase, path string, db *gorm.DB, mode string, instances, workers int) observation {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	ticket := kernel.NewID()
	var owner *demoOwner
	if mode == "graceful" || mode == "crash" {
		owner = startOwner(t, ctx, path, ticket, c, mode)
	}
	tr := new(executionTrace)
	// 让前两笔订单同时停留在 calc 内，避免多实例已启动、实际却由单个 worker 串行跑完。
	var overlap atomic.Int32
	if mode == "split" || (mode == "pool" && c.id == "demo_map_reduce") {
		both := make(chan struct{})
		tr.after = func(call invocation) {
			if call.Node != "calc" {
				return
			}
			if overlap.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(5 * time.Second):
				tr.EngineError(fmt.Errorf("two order branches did not overlap"))
			}
		}
	}
	var engines []engine.Engine
	for range instances {
		pool := demoDB(t, path)
		if owner != nil {
			owner.checkLease(t, pool, mode, tr)
		}
		engines = append(engines, demoEngine(t, pool, tr, workers, 30*time.Second))
	}
	var id string
	var previous []invocation
	var takeover invocation
	if owner != nil {
		id = owner.ready.ID
		previous, takeover = owner.exit(t, mode)
	} else {
		policy := graph.ExecParallel
		if mode == "serial" {
			policy = graph.ExecSerial
		}
		rec, err := engines[0].Start(ctx, c.request(t, ticket, policy))
		if err != nil {
			t.Fatal(err)
		}
		id = rec.TaskID
	}
	if c.id == "demo_wait_wake" {
		wakeDemo(t, ctx, engines[len(engines)-1], id, c.name)
	}
	waitPersisted(t, ctx, db, id)
	for _, e := range engines {
		if err := e.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	current := tr.snapshot(t)
	if tr.after != nil && overlap.Load() != 3 {
		t.Fatalf("expected three order calculations, got %d", overlap.Load())
	}
	if owner != nil {
		// 原进程在调用前交还或在结果保存前退出时，接管方必须按同一身份继续。
		// 已执行但未落库的操作还要求新旧两次的入参和业务结果一致。
		matched := 0
		for _, call := range current {
			if call.Activity && call.Key == takeover.Key && call.Node == takeover.Node && !call.Recheck {
				matched++
				if mode == "crash" && call.Detail != takeover.Detail {
					t.Fatalf("replayed node %s changed input or output", call.Node)
				}
			}
		}
		if matched != 1 {
			t.Fatalf("expected one takeover for %s %+v, got %d", takeover.Node, takeover.Key, matched)
		}
	}
	calls := append(previous, current...)
	obs := inspectResult(t, db, c, ticket, id, engines[0].Kind(), calls, takeover)
	activities := 0
	reached := false
	for _, call := range calls {
		if call.Activity {
			activities++
			reached = reached || call.Node == c.cut
		}
	}
	// 以实际串行路径确认故障点可由 worker 领取，避免图调整后在内联或未命中的节点上等待。
	if mode == "serial" && ((c.cut != "" && !reached) || (c.cut == "" && activities != 0)) {
		t.Fatalf("invalid takeover point %q for %d executed activities", c.cut, activities)
	}
	t.Logf("%s: activities=%d inline_records=%d takeover=%s replay=%t", mode, activities, len(calls)-activities, takeover.Node, mode == "crash")
	return obs
}

// inspectResult 从终态执行表而非内存快照构造对照，跨进程检查外键归属、子任务结果和领取次数。
// 归一化只移除随机身份、时间与合法的完成顺序差异，不移除失败原因、Slot 或数组顺序。
func inspectResult(t *testing.T, db *gorm.DB, c demoCase, ticket, root, kind string, calls []invocation, takeover invocation) observation {
	t.Helper()
	var tasks []durable.DurableTask
	if err := db.Omit("Graph").Where(map[string]any{"TicketID": ticket}).Find(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]durable.DurableTask, len(tasks))
	var ids []string
	for _, task := range tasks {
		if task.EngineKind != kind || task.Awaited || !graph.IsTerminal(task.Status) || task.FinishedAt == nil {
			t.Fatalf("unexpected task state: %s %s awaited=%v", task.TaskID, task.Status, task.Awaited)
		}
		ids = append(ids, task.TaskID)
		byID[task.TaskID] = task
	}
	head, ok := byID[root]
	if !ok || head.GraphID != c.id || head.ParentTaskID != "" || head.ParentRunID != "" || head.Depth != 0 {
		t.Fatalf("missing or invalid root %s", root)
	}
	c.check(t, head.Task)
	var runs []durable.DurableRun
	if err := db.Select("RunID", "TaskID", "EngineKind", "Status", "WaitReason", "Attempt", "LeaseUntil", "LeaseToken", "Result", "Arrivals").
		Where(map[string]any{"TaskID": ids}).Find(&runs).Error; err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	runCount := map[string]int{}
	for _, r := range runs {
		if r.EngineKind != kind || !graph.IsTerminal(r.Status) || r.Result != nil || r.LeaseUntil != 0 || r.WaitReason != "" || len(r.Arrivals) != 0 {
			t.Fatalf("unexpected run state: %s %s", r.RunID, r.Status)
		}
		owners[r.RunID] = r.TaskID
		runCount[r.TaskID]++
	}
	claims := activityKeys(t, calls, owners)
	if takeover.Node != "" {
		claims[takeover.Key.RunID]++ // 原进程的领取也占用一次令牌，不能重复计入提交结果
	}
	obs := observation{}
	scopes := map[string]string{}
	for _, task := range tasks {
		if runCount[task.TaskID] == 0 {
			t.Fatalf("missing runs for %s", task.TaskID)
		}
		if task.TaskID != root {
			p, ok := byID[task.ParentTaskID]
			if !ok || task.Depth != p.Depth+1 || owners[task.ParentRunID] != p.TaskID {
				t.Fatalf("orphan task %s in slot %s", task.TaskID, task.Slot)
			}
		}
		raw, err := json.Marshal([]any{task.GraphID, task.GraphVersion, task.Depth, task.Slot, task.Input})
		if err != nil {
			t.Fatal(err)
		}
		scopes[task.TaskID] = string(raw)
	}
	for _, task := range tasks {
		raw, err := json.Marshal([]any{task.Status, task.Error, task.Output, task.Version})
		if err != nil {
			t.Fatal(err)
		}
		obs["task "+scopes[task.ParentTaskID]+" → "+scopes[task.TaskID]+" "+string(raw)]++
	}
	for _, r := range runs {
		if kind == engine.KindDurable && r.LeaseToken != claims[r.RunID] {
			t.Fatalf("run %s: claims=%d, accounted=%d", r.RunID, r.LeaseToken, claims[r.RunID])
		}
		obs[fmt.Sprintf("run %s %s attempt=%d", scopes[r.TaskID], r.Status, r.Attempt)]++
	}
	for _, call := range calls {
		scope := scopes[call.Key.TaskID]
		if call.Key.TaskID != "" && scope == "" {
			t.Fatalf("call outside ticket: %s %+v", call.Node, call.Key)
		}
		obs["node "+call.Node+" "+scope+" "+call.Detail]++
	}
	// 所有引擎已关闭。仅删除本轮已核验的记录，不清理其他 Ticket 或用户已有数据。
	if err := db.Transaction(func(tx *gorm.DB) error {
		if res := tx.Where(map[string]any{"TaskID": ids}).Delete(&durable.DurableRun{}); res.Error != nil || res.RowsAffected != int64(len(runs)) {
			return fmt.Errorf("delete runs: rows=%d err=%v", res.RowsAffected, res.Error)
		}
		if res := tx.Where(map[string]any{"TicketID": ticket, "TaskID": ids}).Delete(&durable.DurableTask{}); res.Error != nil || res.RowsAffected != int64(len(ids)) {
			return fmt.Errorf("delete tasks: rows=%d err=%v", res.RowsAffected, res.Error)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return obs
}
