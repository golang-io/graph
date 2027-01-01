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
	"github.com/golang-io/graph/service"
	"gorm.io/gorm"
)

// TestRuntimeCloseStopsScheduling 暂停已获准的 Signal 路由。关闭必须先停调度，
// 不得等到 Signal 返回才停，也不能提前拒绝接下来进入引擎的这次取消。
func TestRuntimeCloseStopsScheduling(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	routing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	scanner := make(chan context.Context, 1)
	var firstScan, firstRoute sync.Once
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:hold_signal_route", func(tx *gorm.DB) {
		if isDiscovery(tx) {
			// SQLite 领取查询直接使用调度器的 stop 上下文，不依赖定时等待判断停机顺序。
			firstScan.Do(func() { scanner <- tx.Statement.Context })
		}
		if slices.Equal(tx.Statement.Selects, []string{"EngineKind", "Status", "StartedAt"}) {
			firstRoute.Do(func() {
				close(routing)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	e := r.open(opWith(t, blocking), slowOpts, 0, nil)
	rt := &service.Runtime{Engines: service.NewEngineRegistry(r.db)}
	if err := rt.Engines.Register(e); err != nil {
		t.Fatal(err)
	}
	rec, err := rt.Engines.Start(ctx, engine.KindDurable, engine.StartRequest{Graph: opThenEnd("v")})
	if err != nil {
		t.Fatal(err)
	}
	r.waitRun(rec.TaskID, "a", func(run durable.DurableRun) bool { return run.Status == graph.RUNNING })
	scan := <-scanner
	signalDone, closed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := rt.Engines.Cancel(ctx, rec.TaskID, "already accepted")
		signalDone <- err
	}()
	select {
	case <-routing:
	case <-ctx.Done():
		t.Fatal("signal did not enter routing")
	}
	go func() { closed <- rt.Close(ctx) }()
	select {
	case <-scan.Done():
	case <-ctx.Done():
		t.Fatal("runtime waited for routing before stopping scheduling")
	}
	if _, err := rt.Engines.Start(ctx, engine.KindDurable, engine.StartRequest{}); !errors.Is(err, engine.ErrConflict) {
		t.Fatalf("new submission during close: %v", err)
	}
	release()
	if err := <-signalDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, rec.TaskID, graph.CANCELED)
}

// TestLiveTakeover 两个实例共用执行库，B 在 A 退出前已启动，不修改时钟、不重启 B。
// 正常退出时 A 完成首节点，B 只执行后继；强制退出时 B 在真实租约到期后重做首节点。
func TestLiveTakeover(t *testing.T) {
	for _, mode := range []string{"graceful", "expired"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t)
			opt := durable.Options{Workers: 1, PollInterval: 5 * time.Millisecond,
				LeaseDuration: 600 * time.Millisecond, RecoveryInterval: 30 * time.Millisecond}
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			a := r.open(opWith(t, func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
				close(entered)
				select {
				case <-resume:
					return node.NodeOutput{}, nil
				case <-ctx.Done():
					return node.NodeOutput{}, ctx.Err()
				}
			}), opt, 0, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rec, err := a.Start(ctx, engine.StartRequest{Graph: relayChain(2)})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var calls sync.Map
			var total atomic.Int64
			b := r.open(counted(&calls, &total), opt, 0, nil)
			want := int64(2)
			if mode == "expired" {
				crash(a)
			} else {
				want = 1
				done := make(chan error, 1)
				go func() { done <- a.Close(ctx) }()
				// 等到 A 禁止继续领取后才允许当前节点完成。
				for {
					if _, err := a.Start(ctx, engine.StartRequest{}); errors.Is(err, engine.ErrUnsupported) {
						break
					}
					if ctx.Err() != nil {
						t.Fatal(ctx.Err())
					}
					time.Sleep(time.Millisecond)
				}
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			waitStatus(t, b, rec.TaskID, graph.SUCCEEDED)
			if total.Load() != want {
				t.Fatalf("survivor executions=%d, want %d", total.Load(), want)
			}
		})
	}
}

// TestCloseStopsBlockedScans 占用唯一连接，确保关闭能中止不涉及写入的扫描。
// 分别让候选查询、恢复扫描、MySQL 领取事务等连接，排除其他后台工作提前退出造成的误判。
func TestCloseStopsBlockedScans(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *rig
		opt  durable.Options
	}{
		{"discovery", newRig, slowOpts},
		{"recovery", newRig, durable.Options{Workers: 1, PollInterval: time.Hour, LeaseDuration: 150 * time.Millisecond}},
		{"mysql", newMySQLRig, slowOpts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.open(t)
			pool, err := r.db.DB()
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxOpenConns(1)
			scanned := make(chan struct{})
			// 首轮恢复和首次领取并行。先停在申请连接之前，防止恢复协程已经进入
			// 等待队列后测试才读取 WaitCount，导致永远等不到下一次计数增加。
			allowRecovery := make(chan struct{})
			releaseRecovery := sync.OnceFunc(func() { close(allowRecovery) })
			defer releaseRecovery()
			if tc.name == "recovery" {
				if err := r.db.Callback().Query().Before("gorm:query").Register("test:hold_recovery", func(tx *gorm.DB) {
					if slices.Contains(tx.Statement.Selects, "LostCount") {
						<-allowRecovery
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			var once sync.Once
			if err := r.db.Callback().Query().After("gorm:query").Register("test:first_scan", func(tx *gorm.DB) {
				if isDiscovery(tx) {
					once.Do(func() { close(scanned) })
				}
			}); err != nil {
				t.Fatal(err)
			}
			var log errorLog
			eng := r.open(opWith(t, blocking), tc.opt, 0, &log)
			select {
			case <-scanned:
			case <-time.After(3 * time.Second):
				t.Fatal("initial scan did not finish")
			}
			conn, err := pool.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			waits := pool.Stats().WaitCount
			releaseRecovery()
			for deadline := time.Now().Add(3 * time.Second); pool.Stats().WaitCount == waits; {
				if time.Now().After(deadline) {
					t.Fatal("scan did not block on the connection pool")
				}
				time.Sleep(time.Millisecond)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := eng.Close(ctx); err != nil {
				t.Fatalf("close while pool exhausted: %v", err)
			}
			// 后台已经完全退出，再次关闭应立即成功，不依赖新调用方的剩余时间。
			cancel()
			if err := eng.Close(ctx); err != nil {
				t.Fatalf("repeat close: %v", err)
			}
			if log.has("durable:") {
				t.Fatal("canceling a scan should not report an engine error")
			}
		})
	}
}

// TestCloseDuringClaim 在 SQLite 单行 CAS 已提交、MySQL 批量 UPDATE 完成但外层事务尚未提交时关闭。
// 正常关闭交还尚未执行的节点；超时关闭留给租约恢复。未开始的 CAS 不能再发起。
func TestCloseDuringClaim(t *testing.T) {
	for _, tc := range []struct {
		name    string
		open    func(*testing.T) *rig
		claimed int
		force   bool
	}{
		{"cas/graceful", newRig, 1, false},
		{"cas/timeout", newRig, 1, true},
		{"mysql/graceful", newMySQLRig, 3, false},
		{"mysql/timeout", newMySQLRig, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.open(t)
			var ids []string
			t.Cleanup(func() { r.deleteTasks(ids) })
			seeded, updated, resume := make(chan struct{}), make(chan struct{}), make(chan struct{})
			start := sync.OnceFunc(func() { close(seeded) })
			release := sync.OnceFunc(func() { close(resume) })
			defer start()
			defer release()
			if err := r.db.Callback().Query().Before("gorm:query").Register("test:seed_close_batch", func(tx *gorm.DB) {
				if isDiscovery(tx) {
					<-seeded
				}
			}); err != nil {
				t.Fatal(err)
			}
			var held atomic.Bool
			if err := r.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:hold_claim", func(tx *gorm.DB) {
				values, ok := tx.Statement.Dest.(map[string]any)
				if ok && values["Status"] == graph.RUNNING && tx.RowsAffected == int64(tc.claimed) && held.CompareAndSwap(false, true) {
					close(updated)
					<-resume
				}
			}); err != nil {
				t.Fatal(err)
			}
			var calls sync.Map
			var total atomic.Int64
			reg := counted(&calls, &total)
			opt := durable.Options{Workers: 3, ClaimConcurrency: 1, LeaseDuration: time.Minute}
			eng := r.open(reg, opt, 0, nil)
			ctx := context.Background()
			for i := range opt.Workers {
				rec, err := eng.Start(ctx, engine.StartRequest{Graph: relayChain(2)})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, rec.TaskID)
				// 查询时钟可能早于 Start，显式指定顺序，确保首批包含全部候选。
				if err := r.db.Model(&durable.DurableRun{}).Where(map[string]any{"TaskID": rec.TaskID}).
					Update("AvailableAt", i+1).Error; err != nil {
					t.Fatal(err)
				}
			}
			start()
			select {
			case <-updated:
			case <-time.After(5 * time.Second):
				t.Fatal("first claim did not reach the expected update")
			}
			closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- eng.Close(closeCtx) }()
			// 空图不会写库。等待入口明确拒绝请求，确保关闭已经开始再释放领取回执。
			for {
				if _, err := eng.Start(ctx, engine.StartRequest{}); errors.Is(err, engine.ErrUnsupported) {
					break
				}
				if closeCtx.Err() != nil {
					t.Fatal("engine did not stop admitting calls")
				}
				time.Sleep(time.Millisecond)
			}
			if _, err := eng.Signal(ctx, ids[0], engine.Signal{Kind: engine.SignalCancel}); !errors.Is(err, engine.ErrUnsupported) {
				t.Fatalf("signal after close started: %v", err)
			}
			select {
			case err := <-done:
				t.Fatalf("closed before claim acknowledgement: %v", err)
			default:
			}
			if tc.force {
				// 另一个调用方提前超时，正在等待的 Close 仍应等到后台协程全部退出。
				expired, stop := context.WithTimeout(ctx, 0)
				defer stop()
				if err := eng.Close(expired); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("timed close: %v", err)
				}
			}
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				var run durable.DurableRun
				if err := r.db.Where(map[string]any{"TaskID": id}).Take(&run).Error; err != nil {
					t.Fatal(err)
				}
				want, token := graph.PENDING, int64(0)
				if i < tc.claimed {
					token = 1
					if tc.force {
						want = graph.RUNNING
					}
				}
				if run.Status != want || run.LeaseToken != token || run.NodeID != "n0" || run.Result != nil ||
					run.LostCount != 0 || (want == graph.PENDING && run.LeaseUntil != 0) {
					t.Fatalf("run %d: status=%s token=%d node=%s result=%v", i, run.Status, run.LeaseToken, run.NodeID, run.Result)
				}
			}
			// 正常交接无需推进时钟；仅强制退出需要等待租约过期。
			var offset time.Duration
			if tc.force {
				offset = time.Hour
			}
			next := r.open(reg, opt, offset, nil)
			for _, id := range ids {
				waitStatus(t, next, id, graph.SUCCEEDED)
			}
			if total.Load() != 6 {
				t.Fatalf("activity executions=%d, want 6", total.Load())
			}
		})
	}
}
