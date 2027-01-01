package kernel_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"testing"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/internal/jsonx"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/test/engine/enginetest"
)

// TestActivityBatch 对照按相同顺序逐条提交的最终状态。重复、过期、被 any 跳过、
// 首条失败后被取消的结果都不能增加 Version，重试命令只能属于失败的那一条。
func TestActivityBatch(t *testing.T) {
	for _, mode := range []string{"all", "any", "retry", "fail"} {
		t.Run(mode, func(t *testing.T) {
			w := newWorld(t, false)
			g := enginetest.WideFork(4, 0)
			policy := engine.TaskPolicy{}
			if mode == "any" {
				// any 的终点不能要求所有分支都有输出。
				g = enginetest.G([]graph.Node{op("fork", nil), op("a", nil), op("b", nil),
					enginetest.N("join", builtin.Merge, builtin.MergeInput{Mode: node.JoinAny}), finish(nil)},
					enginetest.E("fork", "a"), enginetest.E("fork", "b"),
					enginetest.E("a", "join"), enginetest.E("b", "join"), enginetest.E("join", "finish"))
			} else if mode == "retry" {
				policy.MaxAttempts = 2
			}
			id := w.start(g, nil, policy)
			if mode == "any" {
				w.must(id, w.run(id, w.at(id, "fork", graph.PENDING).RunID))
			}
			var events kernel.ActivityBatch
			for _, r := range w.list(id) {
				if r.Status == graph.PENDING {
					events = append(events, w.run(id, r.RunID))
				}
			}
			if mode == "retry" || mode == "fail" {
				events[0].Err = fmt.Errorf("first branch failed")
			}
			stale := events[0]
			stale.Attempt++
			events = append(kernel.ActivityBatch{stale, events[0]}, events...)
			before := w.task(id).Version
			ch, cmds, err := w.call(id, events)
			if err != nil || ch.Task == nil || w.task(id).Version != before {
				t.Fatalf("batch error or input changed: %v", err)
			}
			// 基准仍从原始状态出发，逐条执行，不复用批处理产生的改动。
			var want []kernel.Command
			for _, ev := range events {
				want = append(want, w.must(id, ev)...)
			}
			if !reflect.DeepEqual(ch.Task, w.task(id)) || !reflect.DeepEqual(cmds, want) {
				t.Fatalf("batch differs from serial: status=%s version=%d commands=%v want %s version=%d %v",
					ch.Task.Status, ch.Task.Version, cmds, w.task(id).Status, w.task(id).Version, want)
			}
			for _, r := range ch.Runs {
				if !reflect.DeepEqual(r, w.runs[id][r.RunID]) {
					t.Fatalf("run %s differs from serial", r.RunID)
				}
			}
		})
	}
}

// TestWideJoinReplay 先派发全部活动，再逆序写回。在最后一条到达前不能提前汇合；
// 过期 Attempt、重复回执和取消后迟到的结果都不能改变 Version 或产生新命令。
func TestWideJoinReplay(t *testing.T) {
	for _, cancelLast := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelLast), func(t *testing.T) {
			const width = 33
			w := newWorld(t, false)
			id := w.start(enginetest.WideFork(width, 0), nil, engine.TaskPolicy{})
			events := make([]kernel.ActivityDone, width)
			for i := range width {
				events[i] = w.run(id, w.at(id, enginetest.BranchID(i), graph.PENDING).RunID)
			}
			for i := width - 1; i >= 0; i-- {
				if graph.IsTerminal(w.task(id).Status) {
					t.Fatalf("premature join, %d outstanding", i+1)
				}
				if i == 0 && cancelLast {
					w.must(id, kernel.Cancel{Reason: "cancel before final arrival"})
				}
				stale := events[i]
				stale.Attempt--
				version := w.task(id).Version
				if cmds := w.must(id, stale); len(cmds) != 0 || w.task(id).Version != version {
					t.Fatal("stale attempt applied")
				}
				w.must(id, events[i])
				if !(i == 0 && cancelLast) {
					version++
				}
				if cmds := w.must(id, events[i]); len(cmds) != 0 || w.task(id).Version != version {
					t.Fatal("duplicate or late completion applied")
				}
			}
			task := w.task(id)
			if cancelLast {
				if task.Status != graph.CANCELED || len(task.Output) != 0 {
					t.Fatalf("cancel lost: %s", task.Status)
				}
			} else if task.Status != graph.SUCCEEDED || enginetest.CheckWideOutput(task.Output, width) != nil {
				t.Fatalf("wrong merge: %s %v", task.Status, task.Output)
			}
		})
	}
}

// lastArrival 构造离最终汇合只差一条回执的内存快照。一次性构造 N-1 个到达值，
// 避免在微基准准备阶段先跑 N 次全量推进。它不替代真实 Fork 和存储层的端到端基准。
func lastArrival(n int) (*engine.Task, []*engine.Run, kernel.ActivityDone) {
	task := &engine.Task{TaskID: "wide", Graph: enginetest.WideFork(n, 0), Version: int64(n), Status: graph.RUNNING}
	runs := make([]*engine.Run, n+1)
	runs[n] = &engine.Run{TaskID: task.TaskID, RunID: "root", NodeID: "fork", Status: graph.SUCCEEDED}
	arrivals := make(map[string]engine.Outputs, n-1)
	for i := range n {
		id := enginetest.BranchID(i)
		r := &engine.Run{TaskID: task.TaskID, RunID: id, NodeID: id, Seq: 2, Attempt: 1, Status: graph.SUCCEEDED,
			Outputs: engine.Outputs{"_start": {}, "fork": {}}, FromEdgeID: id + "_join"}
		runs[i] = r
		if i == n-1 {
			r.Seq, r.Status, r.FromEdgeID = 1, graph.RUNNING, "fork_"+id
			break
		}
		r.Outputs[id] = map[string]any{"v": int64(i + 1)}
		arrivals[r.FromEdgeID] = r.Outputs
	}
	runs[0].NodeID, runs[0].Status, runs[0].WaitReason, runs[0].Arrivals = "join", graph.WAITING, engine.WaitJoin, arrivals
	return task, runs, done(runs[n-1], map[string]any{"v": int64(n)}, nil)
}

// TestUnorderedRuns 写回查询不保证行顺序。对同一批已到达分支和最后一条回执，
// 打乱 Run 顺序不能改变汇合输出、Version、变更列表或提交后的命令。
func TestUnorderedRuns(t *testing.T) {
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		t.Fatal(err)
	}
	task, runs, ev := lastArrival(33)
	env := kernel.Env{Now: t0}
	want, cmds, err := kernel.Apply(reg, task, runs, ev, env)
	if err != nil || want.Task == nil || want.Task.Status != graph.SUCCEEDED {
		t.Fatalf("ordered merge: %v", err)
	}
	rng := rand.New(rand.NewPCG(3, 17))
	for i := range 16 {
		rng.Shuffle(len(runs), func(i, j int) { runs[i], runs[j] = runs[j], runs[i] })
		got, after, err := kernel.Apply(reg, task, runs, ev, env)
		if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(after, cmds) {
			t.Fatalf("shuffle %d changed merge or commands: %v", i, err)
		}
	}
}

// BenchmarkWideJoin 分开测内核最后一次 Apply 和等待记录的 JSON 往返。
// 大档显式开启，不让日常 go test -bench . 意外分配十万分支快照。
func BenchmarkWideJoin(b *testing.B) {
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		b.Fatal(err)
	}
	widths := []int{32, 128, 1024}
	if os.Getenv("GRAPH_BENCH_WIDE") == "1" {
		widths = append(widths, 100_000)
	}
	for _, n := range widths {
		b.Run(fmt.Sprintf("N%d", n), func(b *testing.B) {
			task, runs, ev := lastArrival(n)
			b.Run("FinalApply", func(b *testing.B) {
				var ch kernel.Changes
				for b.Loop() {
					ch, _, err = kernel.Apply(reg, task, runs, ev, kernel.Env{Now: t0})
					if err != nil {
						b.Fatal(err)
					}
				}
				if ch.Task == nil || ch.Task.Status != graph.SUCCEEDED {
					b.Fatal("last arrival did not finish task")
				}
				if err := enginetest.CheckWideOutput(ch.Task.Output, n); err != nil {
					b.Fatal(err)
				}
			})
			b.Run("ArrivalsJSON", func(b *testing.B) {
				raw, err := json.Marshal(runs[0].Arrivals)
				if err != nil {
					b.Fatal(err)
				}
				b.SetBytes(int64(len(raw)))
				for b.Loop() {
					var view map[string]engine.Outputs
					if err := jsonx.DecodeStored(raw, &view); err != nil {
						b.Fatal(err)
					}
					if _, err := json.Marshal(view); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(len(raw)), "json-bytes/op")
			})
		})
	}
}
