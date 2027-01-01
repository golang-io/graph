package durable_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/node"
	"gorm.io/gorm"
)

// TestWorkerCanceledDuringLoad 在读取 Run 前后分别暂停唯一的 worker。
// 取消后即使已读到旧的 RUNNING 快照也不能调用节点，且下一个任务仍能使用该额度。
func TestWorkerCanceledDuringLoad(t *testing.T) {
	for _, stage := range []string{"before", "after"} {
		t.Run(stage, func(t *testing.T) {
			r := newRig(t)
			paused := make(chan struct{})
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var held atomic.Bool
			hold := func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*durable.DurableRun); ok && held.CompareAndSwap(false, true) {
					close(paused)
					<-resume
				}
			}
			query := r.db.Callback().Query()
			var err error
			if stage == "before" {
				err = query.Before("gorm:query").Register("test:pause_load", hold)
			} else {
				err = query.After("gorm:query").Register("test:pause_load", hold)
			}
			if err != nil {
				t.Fatal(err)
			}
			var calls sync.Map
			var total atomic.Int64
			var log errorLog
			eng := r.open(counted(&calls, &total), slowOpts, 0, &log)
			ctx := context.Background()
			req := engine.StartRequest{Graph: opThenEnd("v")}
			first, err := eng.Start(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-paused:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not load run")
			}
			if _, err := eng.Signal(ctx, first.TaskID, engine.Signal{Kind: engine.SignalCancel}); err != nil {
				t.Fatal(err)
			}
			release()
			second, err := eng.Start(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			waitStatus(t, eng, first.TaskID, graph.CANCELED)
			waitStatus(t, eng, second.TaskID, graph.SUCCEEDED)
			if n := total.Load(); n != 1 || log.has("durable: run ") {
				t.Fatalf("executions=%d, unexpected worker error=%t", n, log.has("durable: run "))
			}
		})
	}
}

// delayFirstDelivery 在第一次领取提交后、交付前推进引擎时钟，模拟数据库回执延迟。
// 后续领取和续租均使用偏移后的时间，避免再次扣减租期。
func delayFirstDelivery(t *testing.T, r *rig, delay time.Duration) (func() time.Time, <-chan struct{}) {
	t.Helper()
	var delayed atomic.Bool
	committed := make(chan struct{})
	if err := r.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:delay_delivery", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if ok && values["Status"] == graph.RUNNING && tx.Error == nil && tx.RowsAffected == 1 && delayed.CompareAndSwap(false, true) {
			close(committed)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return func() time.Time {
		if delayed.Load() {
			return time.Now().Add(delay)
		}
		return time.Now()
	}, committed
}

// TestWorkerExpiredDelivery 已过期的 Run 留给恢复扫描，不能产生业务调用，也不能占住唯一的 worker。
func TestWorkerExpiredDelivery(t *testing.T) {
	r := newRig(t)
	clock, committed := delayFirstDelivery(t, r, time.Hour)
	var calls sync.Map
	var total atomic.Int64
	ctx := context.Background()
	eng, err := durable.With(slowOpts)(ctx, engine.EngineConfig{
		DB: r.db, Nodes: counted(&calls, &total), Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(ctx)
	req := engine.StartRequest{Graph: opThenEnd("v")}
	first, err := eng.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-committed:
	case <-time.After(5 * time.Second):
		t.Fatal("first claim did not commit")
	}
	second, err := eng.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, eng, second.TaskID, graph.SUCCEEDED)
	var after durable.DurableRun
	if err := r.db.Where(map[string]any{"TaskID": first.TaskID}).Take(&after).Error; err != nil {
		t.Fatal(err)
	}
	if total.Load() != 1 || after.Status != graph.RUNNING || after.LeaseToken != 1 || after.Result != nil {
		t.Fatalf("executions=%d, expired run status=%s token=%d result=%v", total.Load(), after.Status, after.LeaseToken, after.Result)
	}
}

// TestWorkerRenewsShortLease 模拟 3 秒租约交付时仅剩 600ms。节点等待续租成功才返回，
// 若仍在 1 秒后才首次续租，将错过原租期并触发回收。
func TestWorkerRenewsShortLease(t *testing.T) {
	r := newRig(t)
	clock, _ := delayFirstDelivery(t, r, 2400*time.Millisecond)
	renewed := make(chan struct{})
	notify := sync.OnceFunc(func() { close(renewed) })
	if err := r.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:observe_beat", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if ok && len(values) == 1 && values["LeaseUntil"] != nil && tx.Error == nil && tx.RowsAffected == 1 {
			notify()
		}
	}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	reg := opWith(t, func(ctx context.Context, _ node.NodeInput) (node.NodeOutput, error) {
		calls.Add(1)
		select {
		case <-renewed:
			return node.NodeOutput{Set: map[string]any{"v": "ok"}}, nil
		case <-ctx.Done():
			return node.NodeOutput{}, ctx.Err()
		}
	})
	ctx := context.Background()
	eng, err := durable.With(durable.Options{Workers: 1, LeaseDuration: 3 * time.Second})(ctx,
		engine.EngineConfig{DB: r.db, Nodes: reg, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer crash(eng)
	rec, err := eng.Start(ctx, engine.StartRequest{Graph: opThenEnd("v")})
	if err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, eng, rec.TaskID, graph.SUCCEEDED)
	if calls.Load() != 1 || s.Task.Output["v"] != "ok" {
		t.Fatalf("executions=%d output=%v, want one successful execution", calls.Load(), s.Task.Output)
	}
}
