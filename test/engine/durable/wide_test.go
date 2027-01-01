package durable_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/test"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// TestSavedResultBatch 在 Result 独立提交之后、worker 请求 Task 锁之前同步两个实例。
// 十份结果需要两批；其余 worker 取得锁时不应再全量加载 Run 或重复推进。
func TestSavedResultBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *rig
	}{{"sqlite", newRig}, {"mysql", newMySQLRig}} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rollback=%t", tc.name, rollback), func(t *testing.T) {
				const width = 10
				r := tc.open(t)
				var ids []string
				t.Cleanup(func() { r.deleteTasks(ids) })
				var saves, reads, writes atomic.Int32
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ready := make(chan struct{})
				if err := r.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:saved_batch", func(tx *gorm.DB) {
					if tx.Error != nil || tx.RowsAffected != 1 {
						return
					}
					if tx.Statement.Table == "tb_graph_task" {
						// 首批 Run 已写入，外层事务尚未提交。模拟可重试的数据库冲突，
						// 重新写回必须读取此前独立提交的 Result，不能再次调用业务节点。
						if writes.Add(1) == 1 && rollback {
							tx.AddError(errors.New("injected deadlock during result batch"))
						}
					}
					if len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "Result" {
						if saves.Add(1) == width {
							close(ready)
						}
						select {
						case <-ready:
						case <-ctx.Done():
							t.Error("not all workers saved a result")
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := r.db.Callback().Query().After("gorm:query").Register("test:batch_reads", func(tx *gorm.DB) {
					if _, ok := tx.Statement.Dest.(*[]durable.DurableRun); ok && tx.Error == nil {
						reads.Add(1)
					}
				}); err != nil {
					t.Fatal(err)
				}
				var calls sync.Map
				var total atomic.Int64
				reg := counted(&calls, &total)
				opt := durable.Options{Workers: width / 2, PollInterval: 5 * time.Millisecond}
				a, b := r.open(reg, opt, 0, nil), r.open(reg, opt, 0, nil)
				rec, err := a.Start(ctx, engine.StartRequest{Graph: enginetest.WideFork(width, 0)})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, rec.TaskID)
				s := waitStatus(t, a, rec.TaskID, graph.SUCCEEDED)
				// 等所有排队的 worker 都返回后再断言，不能漏计迟到写回。
				if err := errors.Join(a.Close(ctx), b.Close(ctx)); err != nil {
					t.Fatal(err)
				}
				if err := enginetest.CheckWideOutput(s.Task.Output, width); err != nil {
					t.Fatal(err)
				}
				want := int32(2)
				if rollback {
					want++ // 失败的事务也计入 SQL 尝试次数，但不计入 Version。
				}
				if total.Load() != width || saves.Load() != width || reads.Load() != want || writes.Load() != want || s.Task.Version != width+1 {
					t.Fatalf("calls=%d saves=%d reads=%d writes=%d version=%d", total.Load(), saves.Load(), reads.Load(), writes.Load(), s.Task.Version)
				}
			})
		}
	}
}

// TestWideFork 三个实例竞争同一 Task 的分支。仅指定分支第一次失败，
// 其余节点不得随之重跑；重试必须保留 RunID:Seq，汇合后只有一条路径到达终点。
func TestWideFork(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *rig
	}{{"sqlite", newRig}, {"mysql", newMySQLRig}} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.open(t)
			const width = 32
			var ids []string
			t.Cleanup(func() { r.deleteTasks(ids) })
			var mu sync.Mutex
			keys := make(map[string]string)
			calls := make(map[string]int)
			op := enginetest.OpSpec()
			reg := opWith(t, func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
				mu.Lock()
				key := in.Key.IdempotencyKey()
				calls[in.NodeID]++
				if key == "" || (keys[in.NodeID] != "" && keys[in.NodeID] != key) || calls[in.NodeID] != in.Key.Attempt {
					t.Errorf("invalid execution %s: %+v", in.NodeID, in.Key)
				}
				keys[in.NodeID] = key
				mu.Unlock()
				if in.NodeID == enginetest.BranchID(3) && in.Key.Attempt == 1 {
					return node.NodeOutput{}, errors.New("retry only this branch")
				}
				return op.Execute(ctx, in)
			})
			var log errorLog
			opt := durable.Options{Workers: 3, ClaimBatchSize: 2, PollInterval: 5 * time.Millisecond}
			e := r.open(reg, opt, 0, &log)
			r.open(reg, opt, 0, &log)
			r.open(reg, opt, 0, &log)
			rec, err := e.Start(t.Context(), engine.StartRequest{Graph: enginetest.WideFork(width, 1),
				Policy: engine.TaskPolicy{MaxAttempts: 2, RetryDelayMS: 10}})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, rec.TaskID)
			s := waitStatus(t, e, rec.TaskID, graph.SUCCEEDED)
			if err := enginetest.CheckWideOutput(s.Task.Output, width); err != nil {
				t.Fatal(err)
			}
			finished := 0
			for _, run := range s.Runs {
				if run.Status != graph.SUCCEEDED || len(run.Arrivals) != 0 {
					t.Fatalf("unfinished run %s: %s", run.RunID, run.Status)
				}
				if run.NodeID == "finish" {
					finished++
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(s.Runs) != width+1 || finished != 1 || len(keys) != width || log.has("durable:") {
				t.Fatalf("runs=%d finished=%d executed=%d", len(s.Runs), finished, len(keys))
			}
			for i := range width {
				want := 1
				if i == 3 {
					want++
				}
				if got := calls[enginetest.BranchID(i)]; got != want {
					t.Fatalf("branch %d: attempts=%d want=%d", i, got, want)
				}
			}
		})
	}
}

// TestIndependentTasks 多个提交方共享连接池，校验输出属于各自 Task，不能用固定常量掩盖错投。
func TestIndependentTasks(t *testing.T) {
	r := newRig(t)
	var calls sync.Map
	var total atomic.Int64
	reg := opWith(t, func(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
		total.Add(1)
		if _, dup := calls.LoadOrStore(in.Key.TaskID, in.Key.IdempotencyKey()); dup {
			t.Errorf("duplicate task %s", in.Key.TaskID)
		}
		return node.NodeOutput{Set: map[string]any{"v": in.Key.TaskID}}, nil
	})
	opt := durable.Options{Workers: 4, ClaimBatchSize: 3, PollInterval: 5 * time.Millisecond}
	engines := []engine.Engine{r.open(reg, opt, 0, nil), r.open(reg, opt, 0, nil)}
	var ids [64]string
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := i; j < len(ids); j += 4 {
				rec, err := engines[i%2].Start(t.Context(), engine.StartRequest{Graph: opThenEnd("v")})
				if err != nil {
					t.Error(err)
					return
				}
				ids[j] = rec.TaskID
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		s := waitStatus(t, engines[0], id, graph.SUCCEEDED)
		if s.Task.Output["v"] != id || len(s.Runs) != 1 {
			t.Fatalf("task %s: output=%v runs=%d", id, s.Task.Output, len(s.Runs))
		}
	}
	if total.Load() != int64(len(ids)) {
		t.Fatalf("executions=%d", total.Load())
	}
}

// BenchmarkWideFork 固定 worker 数观察宽度增长；仅轮询 Task.Status，不在等待期间重复读取整图。
func BenchmarkWideFork(b *testing.B) {
	for _, width := range []int{8, 32, 128} {
		b.Run(fmt.Sprintf("N%d", width), func(b *testing.B) {
			db := test.TempDB(b)
			reg, err := enginetest.Registry(enginetest.OpSpec())
			if err != nil {
				b.Fatal(err)
			}
			e, err := durable.With(durable.Options{Workers: 8})(b.Context(), engine.EngineConfig{DB: db, Nodes: reg})
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close(context.Background())
			req := engine.StartRequest{Graph: enginetest.WideFork(width, 0)}
			b.ReportAllocs()
			for b.Loop() {
				ctx, cancel := context.WithTimeout(b.Context(), time.Minute)
				rec, err := e.Start(ctx, req)
				if err != nil {
					cancel()
					b.Fatal(err)
				}
				for {
					var task engine.Task
					err = db.WithContext(ctx).Select("Status", "Output").Where(map[string]any{"TaskID": rec.TaskID}).Take(&task).Error
					if err != nil || graph.IsTerminal(task.Status) {
						cancel()
						if err != nil || task.Status != graph.SUCCEEDED || enginetest.CheckWideOutput(task.Output, width) != nil {
							b.Fatalf("wide fork failed: %s %v", task.Status, err)
						}
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			b.ReportMetric(float64(width), "branches/op")
		})
	}
}
