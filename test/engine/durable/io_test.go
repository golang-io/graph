package durable_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// TestDurableIO 用实际 SQL 验证同一套写回和分页约束。MySQL 仅在配置专用空库时运行。
func TestDurableIO(t *testing.T) {
	for _, db := range []struct {
		name string
		open func(*testing.T) *rig
	}{{"sqlite", newRig}, {"mysql", newMySQLRig}} {
		t.Run(db.name+"/cancel_pages", func(t *testing.T) { checkCancelPages(t, db.open(t)) })
		t.Run(db.name+"/fork_batches", func(t *testing.T) { checkForkBatches(t, db.open(t)) })
		t.Run(db.name+"/relay_reads", func(t *testing.T) { checkRelayReads(t, db.open(t)) })
		t.Run(db.name+"/policy_refresh", func(t *testing.T) { checkPolicyRefresh(t, db.open(t)) })
	}
}

// checkPolicyRefresh 首节点已加载图和输入后，另一个实例为后继设置断点。
// 写回必须读到新策略，断点放行后应该仍能读取完整输入。
func checkPolicyRefresh(t *testing.T, r *rig) {
	var ids []string
	t.Cleanup(func() { r.deleteTasks(ids) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	reg := opWith(t, func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
		if in.NodeID == "n0" {
			close(entered)
			select {
			case <-ctx.Done():
				return node.NodeOutput{}, ctx.Err()
			case <-release:
			}
		}
		return node.NodeOutput{}, nil
	})
	a := r.open(reg, slowOpts, 0, nil)
	b := r.open(reg, slowOpts, 0, nil)
	b.(*durable.Engine).StopScheduling()
	g := enginetest.GI([]string{"value"}, []graph.Node{
		enginetest.N("n0", enginetest.OpType, nil), enginetest.N("n1", enginetest.OpType, nil),
		enginetest.In(enginetest.N("finish", builtin.End, nil), map[string]graph.InputRef{"value": enginetest.R(graph.InputSource, "value")}),
	}, enginetest.E("n0", "n1"), enginetest.E("n1", "finish"))
	rec, err := a.Start(ctx, engine.StartRequest{Graph: g, Input: map[string]any{"value": "original"}})
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, rec.TaskID)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sig := engine.Signal{Kind: engine.SignalResume, Resume: &engine.ResumeRequest{
		Debug: &engine.DebugOptions{Breakpoints: []string{"n1"}},
	}}
	if _, err := b.Signal(ctx, rec.TaskID, sig); err != nil {
		t.Fatal(err)
	}
	resume()
	waiting := waitStatus(t, a, rec.TaskID, graph.WAITING)
	if len(waiting.Runs) != 1 || waiting.Runs[0].NodeID != "n1" || waiting.Runs[0].WaitReason != engine.WaitDebug {
		t.Fatalf("missed dynamic breakpoint: %+v", waiting.Runs)
	}
	if _, err := b.Signal(ctx, rec.TaskID, engine.Signal{Kind: engine.SignalResume}); err != nil {
		t.Fatal(err)
	}
	if got := waitStatus(t, a, rec.TaskID, graph.SUCCEEDED).Task.Output["value"]; got != "original" {
		t.Fatalf("lost task input: %v", got)
	}
}

// checkCancelPages 同一个父任务有三条记录跨页，下一父任务的子 ID 又小于上一页末尾。
// 只允许首轮扫描命中，验证联合游标不会依赖下一轮从头补漏。
func checkCancelPages(t *testing.T, r *rig) {
	var ids []string
	t.Cleanup(func() { r.deleteTasks(ids) })
	now := time.Now().UTC()
	for _, row := range []struct {
		id, parent, parentRun string
		awaited               bool
	}{
		{"z1", "p1", "r1", false}, {"z2", "p1", "r1", false}, {"z3", "p1", "r1", false},
		{"a1", "p2", "r2", false}, {"a2", "p2", "r2", false},
		{"root", "", "", false}, {"waiting", "p2", "r2", true}, {"noRun", "p3", "", false},
	} {
		task := durable.DurableTask{Task: engine.Task{
			TaskID: row.id, ParentTaskID: row.parent, ParentRunID: row.parentRun, StartedAt: now,
			Status: graph.WAITING, EngineKind: engine.KindDurable,
		}, Awaited: row.awaited}
		if err := r.db.Create(&task).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.id)
	}
	e := r.open(opWith(t, blocking), durable.Options{Workers: 1, RecoveryBatchSize: 2,
		RecoveryInterval: time.Hour, RecoveryBatchInterval: time.Millisecond}, 0, nil)
	for _, id := range ids[:5] {
		waitStatus(t, e, id, graph.CANCELED)
	}
	for _, id := range ids[5:] {
		s, err := e.Snapshot(t.Context(), id)
		if err != nil || s.Task.Status != graph.WAITING {
			t.Fatalf("unrelated task %s: status=%s err=%v", id, s.Task.Status, err)
		}
	}
}

// checkForkBatches 在第二批插入成功后注入错误，验证同一外层事务回滚全部批次。
// 再次启动时核对实际分批行数、分支身份及公开快照顺序。
func checkForkBatches(t *testing.T, r *rig) {
	var ids []string
	t.Cleanup(func() { r.deleteTasks(ids) })
	fault := errors.New("injected second batch failure")
	var batches []int64
	fail := true
	if err := r.db.Callback().Create().After("gorm:create").Register("test:fork_batches", func(tx *gorm.DB) {
		if tx.Statement.Table == "tb_graph_run" && tx.Error == nil {
			batches = append(batches, tx.RowsAffected)
			if fail && len(batches) == 2 {
				tx.AddError(fault)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	e := r.open(opWith(t, blocking), slowOpts, 0, nil)
	e.(*durable.Engine).StopScheduling()
	req := engine.StartRequest{Graph: enginetest.WideFork(201, 0)}
	if _, err := e.Start(t.Context(), req); !errors.Is(err, fault) {
		t.Fatalf("second batch: %v", err)
	}
	for _, model := range []any{&durable.DurableTask{}, &durable.DurableRun{}} {
		var count int64
		if err := r.db.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("partial transaction for %T: count=%d err=%v", model, count, err)
		}
	}
	fail, batches = false, nil
	rec, err := e.Start(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, rec.TaskID)
	want := []int64{200, 2}
	if r.db.Dialector.Name() == "sqlite" {
		want = []int64{32, 32, 32, 32, 32, 32, 10}
	}
	if !slices.Equal(batches, want) {
		t.Fatalf("batches=%v want=%v", batches, want)
	}
	s, err := e.Snapshot(t.Context(), rec.TaskID)
	if err != nil || len(s.Runs) != 202 {
		t.Fatalf("runs=%d err=%v", len(s.Runs), err)
	}
	// 调度已停止，读取到的时间必须来自首次插入，不能依赖后续领取或写回补齐。
	if s.Task.CreatedAt.IsZero() || s.Task.UpdatedAt.IsZero() {
		t.Fatal("missing task timestamps")
	}
	seen := map[string]bool{}
	for i, run := range s.Runs {
		if run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() {
			t.Fatalf("missing timestamps for run %s", run.RunID)
		}
		if seen[run.NodeID] || (i > 0 && s.Runs[i-1].RunID >= run.RunID) {
			t.Fatalf("duplicate node or unordered snapshot: %+v", run)
		}
		seen[run.NodeID] = true
	}
}

// checkRelayReads 在同一接力链只读一次图和输入；每次写回与接力准备都重新查动态列。
// 终态观测使用 Count，避免把测试自身的快照查询计入 worker SQL。
func checkRelayReads(t *testing.T, r *rig) {
	var ids []string
	t.Cleanup(func() { r.deleteTasks(ids) })
	var reads, full, writes atomic.Int32
	if err := r.db.Callback().Query().After("gorm:query").Register("test:task_projection", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*engine.Task); ok {
			reads.Add(1)
			if !slices.Contains(tx.Statement.Omits, "Graph") || !slices.Contains(tx.Statement.Omits, "Input") {
				full.Add(1)
			}
		}
		if _, ok := tx.Statement.Dest.(*[]durable.DurableRun); ok && strings.Contains(tx.Statement.SQL.String(), "ORDER BY") {
			t.Errorf("writeback sorted runs: %s", tx.Statement.SQL.String())
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.db.Callback().Update().After("gorm:update").Register("test:task_columns", func(tx *gorm.DB) {
		// 精确更新（包括单列 Result 写入）也应由 GORM 刷新 UpdatedAt，不能覆盖 CreatedAt。
		sql := tx.Statement.SQL.String()
		if !strings.Contains(sql, tx.Statement.Quote("UpdatedAt")+"=") || strings.Contains(sql, tx.Statement.Quote("CreatedAt")+"=") {
			t.Errorf("unexpected timestamp update: %s", sql)
		}
		if tx.Statement.Table != "tb_graph_task" {
			return
		}
		writes.Add(1)
		for _, column := range []string{"Input", "Graph", "Policy", "Paused", "StartedAt", "TicketID"} {
			if strings.Contains(tx.Statement.SQL.String(), tx.Statement.Quote(column)+"=") {
				t.Errorf("unexpected task write: %s", tx.Statement.SQL.String())
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		t.Fatal(err)
	}
	e := r.open(reg, durable.Options{Workers: 1, MaxRelayCount: 3}, 0, nil)
	for i := range 2 {
		rec, err := e.Start(t.Context(), engine.StartRequest{Graph: relayChain(4), TicketID: fmt.Sprintf("chain-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.TaskID)
		for deadline := time.Now().Add(5 * time.Second); ; {
			var count int64
			if err := r.db.Model(&engine.Task{}).Where(map[string]any{"TaskID": rec.TaskID, "Status": graph.SUCCEEDED}).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if count == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("relay chain did not finish")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if reads.Load() != 16 || full.Load() != 2 || writes.Load() != 8 {
		t.Fatalf("task reads=%d full=%d writes=%d", reads.Load(), full.Load(), writes.Load())
	}
}
