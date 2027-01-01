package durable_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// relayChain 构造连续的活动节点，末尾的内联 end 不占执行额度。
func relayChain(n int) graph.Graph {
	var nodes []graph.Node
	var edges []graph.Edge
	for i := range n {
		id := fmt.Sprintf("n%d", i)
		nodes = append(nodes, enginetest.N(id, enginetest.OpType, enginetest.OpInput{}))
		if i > 0 {
			edges = append(edges, enginetest.E(nodes[i-1].ID, id))
		}
	}
	edges = append(edges, enginetest.E(nodes[n-1].ID, "finish"))
	return enginetest.G(append(nodes, enginetest.N("finish", builtin.End, nil)), edges...)
}

// TestRelayLimit 记录每次从数据库重新发现任务时已经执行的节点数。
// 首次分发不计入接力次数；重新分发后从零计数，负值完全禁用接力。
func TestRelayLimit(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  []int
	}{
		{0, []int{0, 9}},
		{2, []int{0, 3, 6, 9}},
		{-1, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}},
	} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			r := newRig(t)
			var calls sync.Map
			var total atomic.Int64
			var discovered []int
			if err := r.db.Callback().Query().After("gorm:query").Register("test:relay_scans", func(tx *gorm.DB) {
				if isDiscovery(tx) && tx.RowsAffected > 0 {
					discovered = append(discovered, int(total.Load()))
				}
			}); err != nil {
				t.Fatal(err)
			}
			eng := r.open(counted(&calls, &total), durable.Options{Workers: 1, MaxRelayCount: tc.limit, PollInterval: time.Minute}, 0, nil)
			rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: relayChain(10)})
			if err != nil {
				t.Fatal(err)
			}
			waitStatus(t, eng, rec.TaskID, graph.SUCCEEDED)
			// 等调度循环退出再读取其记录，避免与最后一轮扫描并发。
			if err := eng.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if total.Load() != 10 || !slices.Equal(discovered, tc.want) {
				t.Fatalf("executions=%d, rediscovery at %v, want %v", total.Load(), discovered, tc.want)
			}
		})
	}
}

// TestRelayYieldsToOlderTask 让唯一的 worker 执行长流程，期间提交一个到期更早的短流程。
// 一次直接接力后必须交还额度，由调度器按 AvailableAt 先领取短流程。
func TestRelayYieldsToOlderTask(t *testing.T) {
	r := newRig(t)
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var order []string
	reg := opWith(t, func(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
		order = append(order, in.NodeID)
		if in.NodeID == "n0" {
			close(started)
			<-resume
		}
		if in.NodeID == "a" {
			return node.NodeOutput{Set: map[string]any{"v": "ok"}}, nil
		}
		return node.NodeOutput{}, nil
	})
	eng := r.open(reg, durable.Options{Workers: 1, MaxRelayCount: 1, PollInterval: time.Minute}, 0, nil)
	ctx := context.Background()
	long, err := eng.Start(ctx, engine.StartRequest{Graph: relayChain(4)})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("long task did not start")
	}
	short, err := eng.Start(ctx, engine.StartRequest{Graph: opThenEnd("v")})
	if err != nil {
		t.Fatal(err)
	}
	// 消除同毫秒创建时按 RunID 排序的不确定性。
	if err := r.db.Model(&durable.DurableRun{}).Where(map[string]any{"TaskID": short.TaskID}).Update("AvailableAt", 1).Error; err != nil {
		t.Fatal(err)
	}
	release()
	waitStatus(t, eng, short.TaskID, graph.SUCCEEDED)
	waitStatus(t, eng, long.TaskID, graph.SUCCEEDED)
	if err := eng.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"n0", "n1", "a", "n2", "n3"}; !slices.Equal(order, want) {
		t.Fatalf("execution order = %v, want %v", order, want)
	}
}

// TestRelayNotification 先让调度器查完首节点之后的空批次，再让首节点结束。
// 只有接力未命中或还有并行分支时才需要额外扫描，不能依赖很长的轮询周期来发现后继。
func TestRelayNotification(t *testing.T) {
	fork := enginetest.G([]graph.Node{
		enginetest.N("fork", enginetest.OpType, nil),
		enginetest.N("left", enginetest.OpType, nil),
		enginetest.N("right", enginetest.OpType, nil),
		enginetest.N("join", builtin.Merge, builtin.MergeInput{Mode: "all"}),
		enginetest.N("finish", builtin.End, nil),
	}, enginetest.E("fork", "left"), enginetest.E("fork", "right"),
		enginetest.E("left", "join"), enginetest.E("right", "join"), enginetest.E("join", "finish"))
	for _, tc := range []struct {
		name       string
		graph      graph.Graph
		conflict   bool
		wantClaims int32
		wantWake   bool
	}{
		{"single", relayChain(2), false, 2, false},
		{"conflict", relayChain(2), true, 3, true},
		{"fork", fork, false, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			idle := make(chan struct{})
			var claimed, scans atomic.Int32
			if err := r.db.Callback().Query().After("gorm:query").Register("test:relay_idle", func(tx *gorm.DB) {
				if !isDiscovery(tx) || claimed.Load() == 0 {
					return
				}
				if scans.Add(1) == 1 {
					close(idle)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.db.Callback().Update().Before("gorm:update").Register("test:relay_conflict", func(tx *gorm.DB) {
				values, ok := tx.Statement.Dest.(map[string]any)
				if ok && values["Status"] == graph.RUNNING && claimed.Add(1) == 2 && tc.conflict {
					tx.AddError(errors.New("database is locked"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			reg := opWith(t, func(ctx context.Context, _ node.NodeInput) (node.NodeOutput, error) {
				select {
				case <-idle:
					return node.NodeOutput{}, nil
				case <-ctx.Done():
					return node.NodeOutput{}, ctx.Err()
				}
			})
			eng := r.open(reg, durable.Options{Workers: 2, PollInterval: time.Minute}, 0, nil)
			rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: tc.graph})
			if err != nil {
				t.Fatal(err)
			}
			waitStatus(t, eng, rec.TaskID, graph.SUCCEEDED)
			if err := eng.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if claimed.Load() != tc.wantClaims || (scans.Load() > 1) != tc.wantWake {
				t.Fatalf("claims=%d scans=%d, want claims=%d wake=%t", claimed.Load(), scans.Load(), tc.wantClaims, tc.wantWake)
			}
		})
	}
}
