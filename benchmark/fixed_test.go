package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/test/engine/enginetest"
)

// TestScalePlans 不访问数据库，检查两档全量规模、64 位读放大计算和显式授权条件。
func TestScalePlans(t *testing.T) {
	for _, tc := range []struct {
		c                 config
		tasks, runs, rows int64
	}{
		{config{scenario: "backlog", count: 1_000_000}, 1_000_000, 1_000_000, 1_000_000},
		{config{scenario: "fork", branches: 100_000, conns: 4}, 1, 100_001, 10_000_100_000},
	} {
		c := tc.c
		if c.checkScenario() == nil {
			t.Fatal("large execution allowed without opt-in")
		}
		c.plan = true
		if err := c.checkScenario(); err != nil {
			t.Fatal(err)
		}
		p := c.planFields()
		if p["tasks"] != tc.tasks || p["runs"] != tc.runs || p["baseline_full_run_rows"] != tc.rows {
			t.Fatal(p)
		}
	}
	for _, c := range []config{
		{scenario: "backlog"}, {scenario: "backlog", count: 1_000_001, large: true},
		{scenario: "backlog", count: 9, history: -1}, {scenario: "fork", branches: 2, conns: 1},
		{scenario: "fork", count: 2, branches: 2, conns: 4}, {scenario: "online", history: 1},
	} {
		if c.checkScenario() == nil {
			t.Fatalf("invalid configuration accepted: %+v", c)
		}
	}
}

// TestBacklogIdentity 核对百万规模的首尾编号、历史行隔离及同一活动重复、错投和漏执行。
func TestBacklogIdentity(t *testing.T) {
	w := newWorkset(config{scenario: "backlog", count: 1_000_000, history: 1_000_000}, "stress-"+kernel.NewID())
	for _, i := range []int{0, 1, 499, 500, 999999} {
		task, run := w.pair(i + w.history)
		if got, err := w.index(task); err != nil || got != i {
			t.Fatalf("index(%s)=%d: %v", task, got, err)
		}
		if _, err := w.index(run); err == nil {
			t.Fatal("RunID accepted as TaskID")
		}
	}
	for _, i := range []int{0, w.history - 1, w.history + len(w.seen)} {
		task, _ := w.pair(i)
		if _, err := w.index(task); err == nil {
			t.Fatalf("accepted non-active id %s", task)
		}
	}
	m := newMonitor(1)
	m.fixed = w
	w.start = time.Now()
	close(w.gate)
	id, run := w.pair(w.history)
	in := node.NodeInput{NodeID: "work", Params: enginetest.OpInput{}, Key: node.RunKey{TaskID: id, RunID: run, Attempt: 1, Seq: 2}}
	if _, err := w.execute(m, enginetest.OpSpec(), t.Context(), in); err != nil {
		t.Fatal(err)
	}
	m.TaskChanged(id)
	m.TaskChanged(id)
	if _, err := w.execute(m, enginetest.OpSpec(), t.Context(), in); err == nil {
		t.Fatal("duplicate accepted")
	}
	in.Key.TaskID, _ = w.pair(w.history + 1)
	if _, err := w.execute(m, enginetest.OpSpec(), t.Context(), in); err == nil {
		t.Fatal("wrong RunID accepted")
	}
	if m.errors.Load() != 3 || m.duplicates.Load() != 1 || w.executed != 1 || w.finished != 1 {
		t.Fatal("duplicate/foreign execution miscounted")
	}
	if err := w.verifyAll(nil); err == nil {
		t.Fatal("missing tasks not detected before SQL verification")
	}
}

// TestForkIdentity 同一 Task 的分支应各自计数，交换 RunID 或调换聚合字段都必须失败。
func TestForkIdentity(t *testing.T) {
	w := newWorkset(config{scenario: "fork", branches: 2}, "stress-"+kernel.NewID())
	w.parent = "p"
	w.branchRuns = []string{"l", "r"}
	m := newMonitor(1)
	m.fixed = w
	m.TaskChanged("p") // Start 回调必须排除
	w.start = time.Now()
	close(w.gate)
	for _, i := range []int{1, 0} {
		in := node.NodeInput{NodeID: enginetest.BranchID(i), Params: enginetest.OpInput{},
			Key: node.RunKey{TaskID: "p", RunID: w.branchRuns[i], Seq: 1, Attempt: 1}}
		if _, err := w.execute(m, enginetest.OpSpec(), t.Context(), in); err != nil {
			t.Fatal(err)
		}
		m.TaskChanged("p")
		in.Key.RunID = w.branchRuns[1-i]
		if _, err := w.execute(m, enginetest.OpSpec(), t.Context(), in); err == nil {
			t.Fatal("swapped branches accepted")
		}
	}
	if w.finished != 2 || w.executed != 2 || m.duplicates.Load() != 0 || m.errors.Load() != 2 {
		t.Fatal("branch counters are inconsistent")
	}
	if enginetest.CheckWideOutput(map[string]any{"b000000": int64(2), "b000001": int64(1)}, 2) == nil {
		t.Fatal("swapped output accepted")
	}
}

// TestFixedMySQL 显式指定专用压测库才运行。跨越 500 行边界且在同一库顺序复跑，
// 第二次通过空库检查也证明第一次没有遗留历史、分支或在途行。
func TestFixedMySQL(t *testing.T) {
	dsn := os.Getenv("GRAPH_BENCH_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set GRAPH_BENCH_MYSQL_DSN to an empty benchmark database with execution tables")
	}
	t.Setenv("GRAPH_TEST_MYSQL_DSN", dsn)
	for _, c := range []config{
		{scenario: "backlog", count: 501, history: 503},
		{scenario: "fork", branches: 17, history: 3},
	} {
		c.instances, c.workers, c.conns, c.batch, c.window = 3, 4, 3, 4, 1
		c.duration, c.interval, c.poll, c.lease, c.drain = time.Minute, time.Second, 10*time.Millisecond, 30*time.Second, 20*time.Second
		var buf bytes.Buffer
		if err := run(c, json.NewEncoder(&buf)); err != nil {
			t.Fatal(err)
		}
		var ready, final bool
		target := float64(c.count + int64(c.branches))
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			var record map[string]any
			if err := json.Unmarshal(line, &record); err != nil {
				t.Fatal(err)
			}
			switch record["event"] {
			case "ready":
				ready = record["pending"] == target && record["claim_explain"] != nil
			case "final":
				final = record["ok"] == true && record["verified"] == target && record["executions"] == target &&
					record["committed"] == target && record["missing"] == float64(0) && record["duplicates"] == float64(0)
				if record["full_run_reads"].(float64) < 1 || record["task_lock_reads"].(float64) < 1 {
					t.Fatalf("SQL instrumentation missing: %s", line)
				}
			}
		}
		if !ready || !final {
			t.Fatalf("incomplete run: %s", buf.String())
		}
	}
}
