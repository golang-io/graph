package durable_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// isDiscovery 按投影列区分领取查询和恢复扫描，避免把其他 Run 查询计入扫描次数。
func isDiscovery(tx *gorm.DB) bool {
	return tx.Statement.Table == "tb_graph_run" && slices.Equal(tx.Statement.Selects, []string{"RunID", "TaskID", "LeaseToken"})
}

// TestDispatcherIdleScan 将轮询周期拉长，验证一次启动只触发一次候选查询。
func TestDispatcherIdleScan(t *testing.T) {
	r := newRig(t)
	var scans atomic.Int32
	first := make(chan struct{})
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:count_discovery", func(tx *gorm.DB) {
		if isDiscovery(tx) && scans.Add(1) == 1 {
			close(first)
		}
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		t.Fatal(err)
	}
	r.open(reg, durable.Options{Workers: 9, ClaimConcurrency: 3, PollInterval: time.Minute}, 0, nil)
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not start")
	}
	// 留出其他协程启动的时间；空库中没有提交通知，也未到下一个轮询周期。
	time.Sleep(100 * time.Millisecond)
	if n := scans.Load(); n != 1 {
		t.Fatalf("idle scans = %d, want 1", n)
	}
}

// TestDispatcherKickDuringScan 在首次查询已读到空结果、调度器尚未进入等待时连续提交任务。
// 一次通知应足以驱动多个批次，且不能在处理旧查询的空结果时丢失。
func TestDispatcherKickDuringScan(t *testing.T) {
	r := newRig(t)
	scanned, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var first atomic.Bool
	if err := r.db.Callback().Query().After("gorm:query").Register("test:hold_empty_scan", func(tx *gorm.DB) {
		if isDiscovery(tx) && tx.RowsAffected == 0 && first.CompareAndSwap(false, true) {
			close(scanned)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	var calls sync.Map
	var total atomic.Int64
	eng := r.open(counted(&calls, &total), durable.Options{
		Workers: 9, ClaimBatchSize: 3, PollInterval: time.Minute,
	}, 0, nil)
	select {
	case <-scanned:
	case <-time.After(5 * time.Second):
		t.Fatal("initial scan did not complete")
	}
	var ids []string
	for range 12 {
		rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: opThenEnd("v")})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.TaskID)
	}
	release()
	for _, id := range ids {
		waitStatus(t, eng, id, graph.SUCCEEDED)
	}
	if n := total.Load(); n != int64(len(ids)) {
		t.Fatalf("executions = %d, want %d", n, len(ids))
	}
}

// TestDispatcherRetriesConflict 模拟扫描死锁及连续四次 CAS 写锁冲突，候选仍在库中。
// 一分钟的轮询周期远大于测试等待时间，调度器必须主动重查，且不能将竞争作为故障上报。
func TestDispatcherRetriesConflict(t *testing.T) {
	r := newRig(t)
	var first atomic.Bool
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:scan_deadlock", func(tx *gorm.DB) {
		if isDiscovery(tx) && first.CompareAndSwap(false, true) {
			tx.AddError(errors.New("deadlock found when trying to get lock"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := r.db.Callback().Update().Before("gorm:update").Register("test:claim_busy", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if ok && tx.Statement.Table == "tb_graph_run" && values["Status"] == graph.RUNNING && attempts.Add(1) <= 4 {
			tx.AddError(errors.New("database is locked"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		t.Fatal(err)
	}
	var log errorLog
	eng := r.open(reg, durable.Options{Workers: 1, PollInterval: time.Minute}, 0, &log)
	rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: opThenEnd("v")})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, eng, rec.TaskID, graph.SUCCEEDED)
	if n := attempts.Load(); n != 5 || log.has("durable: claim:") {
		t.Fatalf("claim attempts = %d, want 5 without a database failure report", n)
	}
}

// TestDispatcherFillsWorkers 用阻塞节点验证领取并发数不会限制执行池大小。
// 满载时再提交两条任务，释放一个额度只允许查询、领取一条，另一条必须留在库中且没有租约。
func TestDispatcherFillsWorkers(t *testing.T) {
	const workers, batchSize = 9, 3
	r := newRig(t)
	var scans, lastLimit atomic.Int32
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:discovery_limit", func(tx *gorm.DB) {
		if !isDiscovery(tx) {
			return
		}
		limit, ok := tx.Statement.Clauses["LIMIT"].Expression.(clause.Limit)
		if !ok || limit.Limit == nil || *limit.Limit < 1 || *limit.Limit > batchSize {
			t.Errorf("invalid discovery limit: %+v", limit)
			return
		}
		lastLimit.Store(int32(*limit.Limit))
		scans.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan string, workers+2)
	release := make(chan struct{})
	reg := opWith(t, func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
		entered <- in.Key.TaskID
		select {
		case <-release:
			return node.NodeOutput{Set: map[string]any{"v": "ok"}}, nil
		case <-ctx.Done():
			return node.NodeOutput{}, ctx.Err()
		}
	})
	eng := r.open(reg, durable.Options{
		Workers: workers, ClaimBatchSize: batchSize, ClaimConcurrency: 2, PollInterval: time.Minute,
	}, 0, nil)
	var ids []string
	var canceled string
	start := func() {
		t.Helper()
		rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: opThenEnd("v")})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.TaskID)
	}
	func() {
		defer close(release)
		for range workers {
			start()
		}
		timeout := time.After(5 * time.Second)
		for i := range workers {
			select {
			case <-entered:
			case <-timeout:
				t.Fatalf("only %d of %d workers started", i, workers)
			}
		}
		full := scans.Load()
		start()
		start()
		if n := scans.Load() - full; n != 0 {
			t.Fatalf("scans while full = %d, want 0", n)
		}
		release <- struct{}{}
		select {
		case canceled = <-entered:
		case <-timeout:
			t.Fatal("returned slot did not start the next job")
		}
		if scans.Load() != full+1 || lastLimit.Load() != 1 {
			t.Fatalf("one returned slot: scans=%d limit=%d, want 1 and 1", scans.Load()-full, lastLimit.Load())
		}
		// 不依赖同一毫秒写入的任务顺序；直接核对尚未执行的记录没有提前领取。
		var pending int64
		if err := r.db.Model(&durable.DurableRun{}).
			Where(map[string]any{"TaskID": ids[workers:], "Status": graph.PENDING, "LeaseToken": 0, "LeaseUntil": 0}).
			Count(&pending).Error; err != nil {
			t.Fatal(err)
		}
		if pending != 1 {
			t.Fatalf("unleased pending runs = %d, want 1", pending)
		}
		// 其他 worker 仍阻塞，取消刚补入的任务必须归还唯一可用的额度。
		if _, err := eng.Signal(context.Background(), canceled, engine.Signal{Kind: engine.SignalCancel}); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-entered:
			if id == canceled || !slices.Contains(ids[workers:], id) {
				t.Fatalf("unexpected replacement task %s after canceling %s", id, canceled)
			}
		case <-timeout:
			t.Fatal("canceled job did not return its slot")
		}
	}()
	for _, id := range ids {
		want := graph.SUCCEEDED
		if id == canceled {
			want = graph.CANCELED
		}
		waitStatus(t, eng, id, want)
	}
}

// TestDispatcherReturnsFailedReservations 首次查询失败，第二次查询拿到整批候选，
// 其中一条 CAS 报错、一条发生锁冲突、一条成功。成功的节点保持阻塞，
// 其余两条必须能在不等待该节点结束的情况下重试并占满执行池。
func TestDispatcherReturnsFailedReservations(t *testing.T) {
	const workers = 3
	r := newRig(t)
	seeded := make(chan struct{})
	var first atomic.Bool
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:fail_first_scan", func(tx *gorm.DB) {
		if isDiscovery(tx) && first.CompareAndSwap(false, true) {
			<-seeded
			tx.AddError(errors.New("injected scan failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := r.db.Callback().Update().Before("gorm:update").Register("test:partial_claim", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if !ok || tx.Statement.Table != "tb_graph_run" || values["Status"] != graph.RUNNING {
			return
		}
		switch attempts.Add(1) {
		case 1:
			tx.AddError(errors.New("injected claim failure"))
		case 2:
			tx.AddError(errors.New("database is locked"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	var log errorLog
	eng := r.open(opWith(t, blocking), durable.Options{
		Workers: workers, ClaimBatchSize: workers, PollInterval: 5 * time.Millisecond,
	}, 0, &log)
	var ids []string
	func() {
		defer close(seeded)
		for range workers {
			rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: opThenEnd("v")})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, rec.TaskID)
		}
	}()
	for _, id := range ids {
		r.waitRun(id, "a", func(run durable.DurableRun) bool { return run.Status == graph.RUNNING })
	}
	if attempts.Load() != workers+2 || !log.has("injected scan failure") || !log.has("injected claim failure") {
		t.Fatalf("unexpected recovery: attempts=%d, want both injected failures and %d attempts", attempts.Load(), workers+2)
	}
	// 取消阻塞中的活动，保证正常关闭不会依赖 Close 超时。
	for _, id := range ids {
		if _, err := eng.Signal(context.Background(), id, engine.Signal{Kind: engine.SignalCancel}); err != nil {
			t.Fatal(err)
		}
	}
}
