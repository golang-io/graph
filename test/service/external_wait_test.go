package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/immediate"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/service"
	"github.com/golang-io/graph/test"
)

// probe 用外部条件决定下一步；唤醒本身不能让节点越过条件检查。
type probe func(context.Context, node.NodeInput) (node.NodeOutput, error)

func (probe) Spec() node.NodeSpec {
	return node.WithParams(node.NodeSpec{ID: "probe", Name: "检查条件", Endpoints: node.DefaultEndpoints()}, struct{}{})
}

func (p probe) Execute(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	return p(ctx, in)
}

// 每次启动重新打开同一临时文件，验证 durable 不依赖旧进程的内存。
func openRuntime(t *testing.T, kind, path string, p probe) *service.Runtime {
	t.Helper()
	db := test.MustOpen(t, path)
	build := engine.Builder(immediate.Build)
	if kind == engine.KindDurable {
		build = durable.With(durable.Options{Workers: 2, PollInterval: 5 * time.Millisecond, LeaseDuration: time.Second})
	}
	rt, err := service.Start(t.Context(), service.Options{DB: db, Nodes: []node.Node{p}, Builders: []engine.Builder{build}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })
	return rt
}

func startProbes(t *testing.T, rt *service.Runtime, kind string, ids ...string) string {
	t.Helper()
	g := graph.Graph{Nodes: []graph.Node{{ID: "start", Kind: builtin.Start}}}
	for _, id := range ids {
		g.Nodes = append(g.Nodes, graph.Node{ID: id, Kind: "probe"}, graph.Node{ID: id + "End", Kind: builtin.End})
		g.Edges = append(g.Edges, graph.Edge{ID: id + "In", From: "start.Out", To: id + ".In"},
			graph.Edge{ID: id + "Out", From: id + ".Out", To: id + "End.In"})
	}
	rec, err := rt.Start(t.Context(), engine.StartRequest{Engine: kind, Graph: g, Policy: engine.TaskPolicy{ExecutionMode: graph.ExecParallel}})
	if err != nil {
		t.Fatal(err)
	}
	return rec.TaskID
}

// 按写回版本等候，避免把唤醒之前的 WAITING 误认为第二轮等待。
func awaitStatus(t *testing.T, rt *service.Runtime, id string, status graph.StatusCode, after int64) engine.TaskSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		s, err := rt.Engines.Snapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if s.Task.Status == status && s.Task.Version > after {
			return s
		}
		if graph.IsTerminal(s.Task.Status) || ctx.Err() != nil {
			t.Fatalf("want %s after %d, got %+v", status, after, s)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestExternalWait 验证任一键唤醒、重新等待、按版本去重和重启恢复。
func TestExternalWait(t *testing.T) {
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wait.db")
			var calls atomic.Int32
			p := func(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
				if in.Key.Attempt != 1 {
					return node.Fail("唤醒不应消耗重试次数"), nil
				}
				if calls.Add(1) < 3 {
					return node.WaitFor("a", "b"), nil
				}
				return node.Continue(nil, ""), nil
			}
			rt := openRuntime(t, kind, path, p)
			id := startProbes(t, rt, kind, "check")
			first := awaitStatus(t, rt, id, graph.WAITING, 0)
			if first.Runs[0].WaitReason != engine.WaitExternal {
				t.Fatal(first.Runs)
			}
			if _, err := rt.Engines.Resume(t.Context(), id, engine.ResumeRequest{}); !errors.Is(err, engine.ErrConflict) {
				t.Fatalf("debug resume: %v", err)
			}
			// 并发重投跨越 WAITING、PENDING 和 RUNNING，也只能安排一次复查。
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if _, err := rt.Wake(t.Context(), id, "b", 2); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			second := awaitStatus(t, rt, id, graph.WAITING, first.Task.Version)
			if kind == engine.KindDurable {
				if err := rt.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
				rt = openRuntime(t, kind, path, p)
			}
			for _, key := range []string{"b", "other"} {
				rec, err := rt.Wake(t.Context(), id, key, 2)
				if err != nil || rec.Version != second.Task.Version {
					t.Fatalf("unexpected wake: %+v %v", rec, err)
				}
			}
			if _, err := rt.Wake(t.Context(), id, "a", 1); err != nil {
				t.Fatal(err)
			}
			awaitStatus(t, rt, id, graph.SUCCEEDED, second.Task.Version)
			if calls.Load() != 3 {
				t.Fatal(calls.Load())
			}
		})
	}
}

// TestEarlyWake 强制信号在节点检查后、返回 WaitFor 前提交，覆盖丢失唤醒的窗口。
func TestEarlyWake(t *testing.T) {
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			rt := openRuntime(t, kind, filepath.Join(t.TempDir(), "early.db"), func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return node.NodeOutput{}, ctx.Err()
					}
				}
				return node.WaitFor("resource"), nil
			})
			id := startProbes(t, rt, kind, "check")
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("probe did not run")
			}
			rec, err := rt.Wake(t.Context(), id, "resource", 3)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			s := awaitStatus(t, rt, id, graph.WAITING, rec.Version)
			if calls.Load() != 2 {
				t.Fatalf("missed early wake: %+v", s)
			}
			for _, version := range []int64{2, 3} {
				rec, err := rt.Wake(t.Context(), id, "resource", version)
				if err != nil || rec.Version != s.Task.Version {
					t.Fatalf("replayed wake: %+v %v", rec, err)
				}
			}
			if _, err := rt.Engines.Cancel(t.Context(), id, "stop"); err != nil {
				t.Fatal(err)
			}
			if rec, err := rt.Wake(t.Context(), id, "resource", 4); err != nil || rec.Status != graph.CANCELED {
				t.Fatalf("wake after cancel: %+v %v", rec, err)
			}
		})
	}
}

// TestParallelWait 两个分支分别等待，唤醒其一不得让另一分支越过检查。
func TestParallelWait(t *testing.T) {
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			var left, right atomic.Int32
			rt := openRuntime(t, kind, filepath.Join(t.TempDir(), "parallel.db"), func(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
				calls := &left
				if in.NodeID == "right" {
					calls = &right
				}
				if calls.Add(1) == 1 {
					return node.WaitFor(in.NodeID), nil
				}
				return node.Continue(nil, ""), nil
			})
			id := startProbes(t, rt, kind, "left", "right")
			first := awaitStatus(t, rt, id, graph.WAITING, 0)
			if _, err := rt.Wake(t.Context(), id, "left", 1); err != nil {
				t.Fatal(err)
			}
			awaitStatus(t, rt, id, graph.WAITING, first.Task.Version)
			if left.Load() != 2 || right.Load() != 1 {
				t.Fatalf("left=%d right=%d", left.Load(), right.Load())
			}
			if _, err := rt.Wake(t.Context(), id, "right", 1); err != nil {
				t.Fatal(err)
			}
			awaitStatus(t, rt, id, graph.SUCCEEDED, first.Task.Version)
		})
	}
}

// TestWakeByKey 同一键仅在当前 Task 广播；手动接口不能代替业务回调。
// 未携带版本的第二轮通知仍须复查，不能把首次唤醒当成永久放行。
func TestWakeByKey(t *testing.T) {
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			var ready atomic.Bool
			var calls atomic.Int32
			rt := openRuntime(t, kind, filepath.Join(t.TempDir(), "broadcast.db"), func(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
				calls.Add(1)
				if !ready.Load() {
					return node.WaitFor("ready"), nil
				}
				return node.Continue(nil, ""), nil
			})
			id := startProbes(t, rt, kind, "one", "two")
			first := awaitStatus(t, rt, id, graph.WAITING, 0)
			other := startProbes(t, rt, kind, "other")
			untouched := awaitStatus(t, rt, other, graph.WAITING, 0)
			_, err := rt.Engines.Signal(t.Context(), id, engine.Signal{Kind: engine.SignalWake, WaitKey: "ready", WaitingKind: builtin.ManualWait})
			if !errors.Is(err, engine.ErrConflict) {
				t.Fatalf("manual wake: %v", err)
			}
			if _, err := rt.Wake(t.Context(), id, "ready"); err != nil {
				t.Fatal(err)
			}
			second := awaitStatus(t, rt, id, graph.WAITING, first.Task.Version)
			if calls.Load() != 5 {
				t.Fatalf("expected two rechecks, got %d calls", calls.Load())
			}
			ready.Store(true)
			if _, err := rt.Wake(t.Context(), id, "ready"); err != nil {
				t.Fatal(err)
			}
			awaitStatus(t, rt, id, graph.SUCCEEDED, second.Task.Version)
			if s, err := rt.Engines.Snapshot(t.Context(), other); err != nil || s.Task.Version != untouched.Task.Version {
				t.Fatalf("unrelated task changed: %+v %v", s, err)
			}
		})
	}
}

// TestExternalDeadline 无外部信号时到期重新检查，不得直接跳至下游。
func TestExternalDeadline(t *testing.T) {
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			var deadline time.Time
			rt := openRuntime(t, kind, filepath.Join(t.TempDir(), "deadline.db"), func(_ context.Context, _ node.NodeInput) (node.NodeOutput, error) {
				if calls.Add(1) == 1 {
					deadline = time.Now().Add(70 * time.Millisecond).Truncate(time.Millisecond)
					return node.WaitUntil(deadline, "event"), nil
				}
				if time.Now().Before(deadline) {
					return node.Fail("early timeout"), nil
				}
				return node.Continue(nil, ""), nil
			})
			id := startProbes(t, rt, kind, "check")
			awaitStatus(t, rt, id, graph.SUCCEEDED, 0)
			if calls.Load() != 2 {
				t.Fatal(calls.Load())
			}
		})
	}
}

// TestExpiredWaitDoesNotSpin 拒绝复查后继续登记已经过期的截止时间，避免立即反复调度。
func TestExpiredWaitDoesNotSpin(t *testing.T) {
	var calls atomic.Int32
	rt := openRuntime(t, engine.KindImmediate, filepath.Join(t.TempDir(), "expired.db"), func(_ context.Context, _ node.NodeInput) (node.NodeOutput, error) {
		if calls.Add(1) > 2 {
			return node.Finish(nil), nil
		}
		return node.WaitUntil(time.Unix(1, 0), "event"), nil
	})
	id := startProbes(t, rt, engine.KindImmediate, "check")
	awaitStatus(t, rt, id, graph.FAILED, 0)
}
