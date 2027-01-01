package durable_test

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/immediate"
	"github.com/golang-io/graph/engine/kernel"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/service"
	"github.com/golang-io/graph/test"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// TestStartupWithoutDDL 空库与只有公共列的库都能完成构造，启动不建表也不补列。
func TestStartupWithoutDDL(t *testing.T) {
	db, err := test.OpenPlain(filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := db.DB()
	defer pool.Close()
	ctx := t.Context()
	// 通过实际启动入口覆盖定义库和两个引擎，关闭后台调度后再检查数据库。
	start := func() {
		t.Helper()
		rt, err := service.Start(ctx, service.Options{
			DB: db, Builders: []engine.Builder{immediate.Build, durable.With(durable.Options{Workers: 1})},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	start()
	m := db.Migrator()
	if m.HasTable(&service.Definition{}) || m.HasTable(&engine.Task{}) || m.HasTable(&engine.Run{}) {
		t.Fatal("startup created missing tables")
	}
	if err := engine.MigrateExecution(ctx, db); err != nil {
		t.Fatal(err)
	}
	start()
	if m.HasColumn(&durable.DurableRun{}, "LeaseToken") {
		t.Fatal("durable added missing columns")
	}
}

// TestConcurrentRuntimeStartup 使用独立连接池同时启动，已有定义表与执行表不需要 DDL。
func TestConcurrentRuntimeStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	const instances = 6
	dbs := make([]*gorm.DB, instances)
	for i := range dbs {
		dbs[i] = test.MustOpen(t, path)
	}
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for _, db := range dbs {
		wg.Go(func() {
			<-ready
			rt, err := service.Start(t.Context(), service.Options{
				DB: db, Builders: []engine.Builder{immediate.Build, durable.With(durable.Options{Workers: 1})},
			})
			if err != nil {
				t.Error(err)
				return
			}
			if err := rt.Close(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	close(ready)
	wg.Wait()
	checkSchema(t, dbs[0])
	// 此处使用全新 SQLite 库，验证嵌入模型声明的列顺序，而非仅检查同名索引。
	// 旧库可继续使用原索引，因此运行时和复用已有表的集成测试不强制升级。
	for index, want := range map[string][]string{
		"IdxTaskParent": {"ParentTaskID", "Awaited"},
		"IdxRunTask":    {"TaskID"},
	} {
		var got []string
		if err := dbs[0].Raw("SELECT name FROM pragma_index_info(?) ORDER BY seqno", index).Scan(&got).Error; err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s columns=%v want=%v err=%v", index, got, want, err)
		}
	}
}

// checkSchema 不只检查启动结果，也确认并发创建没有遗漏后续列或索引。
func checkSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	m := db.Migrator()
	if !m.HasColumn(&durable.DurableRun{}, "Result") || !m.HasIndex(&durable.DurableTask{}, "IdxTaskAwaited") ||
		!m.HasIndex(&durable.DurableRun{}, "IdxRunLease") || !m.HasIndex(&durable.DurableRun{}, "IdxRunClaim") {
		t.Fatal("incomplete durable schema after concurrent migration")
	}
}

// TestMySQLConcurrentStartup 使用四个已建表的连接池，每个池同时启动两个实例。
func TestMySQLConcurrentStartup(t *testing.T) {
	pools := []*rig{newMySQLRig(t), newMySQLRig(t), newMySQLRig(t), newMySQLRig(t)}
	reg := opWith(t, blocking)
	var wg sync.WaitGroup
	ready := make(chan struct{})
	for i := range 2 * len(pools) {
		wg.Go(func() {
			<-ready
			e, err := durable.With(slowOpts)(t.Context(), engine.EngineConfig{DB: pools[i%len(pools)].db, Nodes: reg})
			if err != nil {
				t.Error(err)
				return
			}
			if err := e.Close(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	close(ready)
	wg.Wait()
	checkSchema(t, pools[0].db)
}

// TestRecoveryStartup 不释放首次恢复查询，确认构造和正常调度都能完成；
// 释放后注入一次查询失败，检查错误交给 Observer 而不是使实例退出。
func TestRecoveryStartup(t *testing.T) {
	r := newRig(t)
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once atomic.Bool
	if err := r.db.Callback().Query().Before("gorm:query").Register("test:block_recovery", func(tx *gorm.DB) {
		if slices.Contains(tx.Statement.Selects, "LostCount") && once.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-resume:
				tx.AddError(errors.New("first recovery scan failed"))
			case <-time.After(5 * time.Second):
				tx.AddError(errors.New("startup blocked by recovery"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	var log errorLog
	var calls sync.Map
	var total atomic.Int64
	e := r.open(counted(&calls, &total), slowOpts, 0, &log)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("initial recovery did not start")
	}
	rec, err := e.Start(t.Context(), engine.StartRequest{Graph: opThenEnd("v")})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, rec.TaskID, graph.SUCCEEDED)
	release()
	for deadline := time.Now().Add(3 * time.Second); !log.has("first recovery scan failed"); {
		if time.Now().After(deadline) {
			t.Fatal("missing recovery error")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestContendedRequeue 让四个实例都读到同一批过期租约，再同时放行。
// 只测恢复阶段：暂停普通领取，确保 Task 查询只能来自错误的竞争回退路径。
func TestContendedRequeue(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *rig
	}{{"sqlite", newRig}, {"mysql", newMySQLRig}} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.open(t)
			const instances, count = 4, 64
			var ids []string
			var tasks []durable.DurableTask
			var runs []durable.DurableRun
			now := time.Now().UTC()
			for range count {
				id := kernel.NewID()
				ids = append(ids, id)
				tasks = append(tasks, durable.DurableTask{Task: engine.Task{
					TaskID: id, EngineKind: engine.KindDurable, Status: graph.RUNNING, StartedAt: now,
				}})
				runs = append(runs, durable.DurableRun{Run: engine.Run{
					TaskID: id, RunID: kernel.NewID(), EngineKind: engine.KindDurable, Status: graph.RUNNING,
					Seq: 1, Attempt: 1, StartedAt: now,
				}, LeaseToken: 1, LeaseUntil: 1})
			}
			t.Cleanup(func() { r.deleteTasks(ids) })
			if err := r.db.Create(&tasks).Error; err != nil {
				t.Fatal(err)
			}
			if err := r.db.Create(&runs).Error; err != nil {
				t.Fatal(err)
			}
			ready, finished := make(chan int64, instances), make(chan struct{}, instances)
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var taskReads atomic.Int32
			q := r.db.Callback().Query()
			if err := q.Before("gorm:query").Register("test:pause_dispatch", func(tx *gorm.DB) {
				if isDiscovery(tx) {
					<-tx.Statement.Context.Done()
					tx.AddError(tx.Statement.Context.Err())
				}
				if _, ok := tx.Statement.Dest.(*engine.Task); ok {
					taskReads.Add(1)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := q.After("gorm:query").Register("test:recovery_barrier", func(tx *gorm.DB) {
				if slices.Contains(tx.Statement.Selects, "LostCount") {
					ready <- tx.RowsAffected
					<-resume
				}
				// 同一恢复协程在整页租约处理完毕后才会开始到期唤醒扫描。
				if tx.Statement.Table == "tb_graph_run" && tx.Statement.Distinct {
					finished <- struct{}{}
				}
			}); err != nil {
				t.Fatal(err)
			}
			opt := durable.Options{Workers: 1, RecoveryBatchSize: count + 1, RecoveryInterval: time.Hour}
			for range instances {
				r.open(opWith(t, blocking), opt, 0, nil)
			}
			deadline := time.After(10 * time.Second)
			for range instances {
				select {
				case n := <-ready:
					if n != count {
						t.Fatalf("found %d expired runs, want %d", n, count)
					}
				case <-deadline:
					t.Fatal("recovery scans did not reach barrier")
				}
			}
			// 一条记录在查询之后、CAS 之前保存了结果，所有实例都必须保留它。
			if err := r.db.Model(&durable.DurableRun{}).Where(map[string]any{"RunID": runs[0].RunID}).
				Select("Result").Updates(&durable.DurableRun{Result: &durable.RunResult{Seq: 1, Attempt: 1}}).Error; err != nil {
				t.Fatal(err)
			}
			release()
			for range instances {
				select {
				case <-finished:
				case <-deadline:
					t.Fatal("recovery scans did not finish")
				}
			}
			var pending int64
			if err := r.db.Model(&durable.DurableRun{}).Where(map[string]any{
				"TaskID": ids, "Status": graph.PENDING, "LostCount": 1, "LeaseToken": 1, "Attempt": 1,
			}).Count(&pending).Error; err != nil {
				t.Fatal(err)
			}
			saved := r.run(runs[0].RunID)
			if taskReads.Load() != 0 || pending != count-1 || saved.Result == nil || saved.Status != graph.RUNNING || saved.LostCount != 0 {
				t.Fatalf("task reads=%d pending=%d saved=%+v", taskReads.Load(), pending, saved)
			}
		})
	}
}

// TestMySQLFinalLossRace 在恢复事务读取 Run 后，从另一连接提交结果或续租。
// 此时 Task 已加锁但 Run 尚未写回；SQLite 单写事务不能模拟这个并发窗口。
func TestMySQLFinalLossRace(t *testing.T) {
	for _, action := range []string{"result", "renew"} {
		t.Run(action, func(t *testing.T) {
			r := newMySQLRig(t)
			var ids []string
			t.Cleanup(func() { r.deleteTasks(ids) })
			reg := opWith(t, blocking)
			seed := r.open(reg, slowOpts, 0, nil)
			seed.(*durable.Engine).StopScheduling()
			rec, err := seed.Start(t.Context(), engine.StartRequest{Graph: opThenEnd("v")})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, rec.TaskID)
			if err := seed.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			run := r.waitRun(rec.TaskID, "a", func(row durable.DurableRun) bool { return row.Status == graph.PENDING })
			if err := r.db.Model(&run).Updates(map[string]any{
				"Status": graph.RUNNING, "LostCount": durable.MaxLost, "LeaseToken": 4, "LeaseUntil": 1,
			}).Error; err != nil {
				t.Fatal(err)
			}

			until := time.Now().Add(time.Hour).UnixMilli()
			var injected atomic.Bool
			finished := make(chan struct{}, 1)
			if err := r.db.Callback().Query().After("gorm:query").Register("test:last_loss", func(tx *gorm.DB) {
				// 下一类恢复扫描开始，说明过期租约的事务及其重试均已结束。
				if tx.Statement.Table == "tb_graph_run" && tx.Statement.Distinct {
					finished <- struct{}{}
				}
				if _, ok := tx.Statement.Dest.(*[]durable.DurableRun); !ok || !injected.CompareAndSwap(false, true) {
					return
				}
				worker := r.db.Model(&durable.DurableRun{}).Where(map[string]any{
					"RunID": run.RunID, "Status": graph.RUNNING, "LeaseToken": 4,
				})
				if action == "result" {
					worker = worker.Select("Result").Updates(&durable.DurableRun{Result: &durable.RunResult{
						Seq: run.Seq, Attempt: run.Attempt, Output: []byte(`{"Set":{"v":"saved"}}`),
					}})
				} else {
					worker = worker.Update("LeaseUntil", until)
				}
				if worker.Error != nil || worker.RowsAffected != 1 {
					t.Errorf("concurrent %s: updated=%d err=%v", action, worker.RowsAffected, worker.Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			e := r.open(reg, durable.Options{Workers: 1, RecoveryInterval: time.Hour}, 0, nil)
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("lease recovery did not finish")
			}
			s, err := e.Snapshot(t.Context(), rec.TaskID)
			if err != nil || !injected.Load() {
				t.Fatalf("snapshot: %v, injected=%v", err, injected.Load())
			}
			got := r.run(run.RunID)
			if action == "result" {
				if s.Task.Status != graph.SUCCEEDED || s.Task.Output["v"] != "saved" || got.Result != nil {
					t.Fatalf("saved result lost: status=%s output=%v error=%s", s.Task.Status, s.Task.Output, s.Task.Error)
				}
			} else if s.Task.Status != graph.RUNNING || got.Status != graph.RUNNING || got.LeaseUntil != until {
				t.Fatalf("renewal lost: status=%s lease=%d error=%s", got.Status, got.LeaseUntil, s.Task.Error)
			}
		})
	}
}

// TestRecoveryPages 预置三条已过期、已有结果的记录。第一页结果损坏，第二页必须按限速继续；
// 只剩一个存活实例时它应当能处理所有 TaskID，不得重新执行业务节点。
func TestRecoveryPages(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *rig
	}{{"sqlite", newRig}, {"mysql", newMySQLRig}} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.open(t)
			ids := []string{"task-00", "task-7f", "task-80"}
			t.Cleanup(func() { r.deleteTasks(ids) })
			var calls sync.Map
			var total atomic.Int64
			reg := counted(&calls, &total)
			// 从真实图生成 RUNNING 初态，固定主键顺序，排除 UUID 随机性。
			for _, id := range ids {
				env := kernel.Env{Now: time.Now().UTC(), NewID: func() string { return id }}
				task, err := kernel.NewTask(engine.KindDurable, engine.StartRequest{Graph: opThenEnd("v")}, reg, env)
				if err != nil {
					t.Fatal(err)
				}
				ch, _, err := kernel.Apply(reg, task, nil, kernel.Started{}, env)
				if err != nil || len(ch.Runs) != 1 {
					t.Fatalf("seed: %v, runs=%d", err, len(ch.Runs))
				}
				run := ch.Runs[0]
				run.Status = graph.RUNNING
				row := durable.DurableRun{Run: *run, LeaseToken: 1, LeaseUntil: 1,
					Result: &durable.RunResult{Seq: run.Seq, Attempt: run.Attempt, Output: []byte(`{"Set":{"v":"saved"}}`)}}
				if err := r.db.Create(&durable.DurableTask{Task: *ch.Task}).Error; err != nil {
					t.Fatal(err)
				}
				if err := r.db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
			// 保留第一条的正确结果，验证隔离只推迟重试，数据修复后能自动恢复。
			var saved string
			if err := r.db.Raw("SELECT Result FROM tb_graph_run WHERE RunID=?", ids[0]).Row().Scan(&saved); err != nil {
				t.Fatal(err)
			}
			if err := r.db.Exec("UPDATE tb_graph_run SET Result=? WHERE RunID=?", "{", ids[0]).Error; err != nil {
				t.Fatal(err)
			}
			var log errorLog
			opt := durable.Options{Workers: 1, RecoveryBatchSize: 1,
				LeaseDuration: 900 * time.Millisecond, RecoveryBatchInterval: 100 * time.Millisecond}
			start := time.Now()
			e := r.open(reg, opt, 0, &log)
			s := waitStatus(t, e, ids[1], graph.SUCCEEDED)
			if time.Since(start) < opt.RecoveryBatchInterval || !log.has(ids[0]) || s.Task.Output["v"] != "saved" {
				t.Fatalf("bad page handling: elapsed=%s reported=%t output=%v", time.Since(start), log.has(ids[0]), s.Task.Output)
			}
			if err := r.db.Exec("UPDATE tb_graph_run SET Result=? WHERE RunID=?", saved, ids[0]).Error; err != nil {
				t.Fatal(err)
			}
			// 健康记录正常推进，只有修复过的异常记录才需要等待隔离期。
			waitStatus(t, e, ids[2], graph.SUCCEEDED)
			s = waitStatus(t, e, ids[0], graph.SUCCEEDED)
			if time.Since(start) < opt.LeaseDuration || total.Load() != 0 || s.Task.Output["v"] != "saved" {
				t.Fatalf("repair: elapsed=%s calls=%d output=%v", time.Since(start), total.Load(), s.Task.Output)
			}
		})
	}
}

// TestCorruptChildIsolation 两条 ChildDone 同页，第一条的 Output 损坏不能阻止第二条投递。
func TestCorruptChildIsolation(t *testing.T) {
	r := newRig(t)
	reg, err := enginetest.Registry(enginetest.OpSpec())
	if err != nil {
		t.Fatal(err)
	}
	seed := r.open(reg, slowOpts, 0, nil)
	durable.DropDeliveries(seed, func(kernel.Command) bool { return true })
	body := enginetest.GI([]string{builtin.MapItemField}, []graph.Node{
		enginetest.In(enginetest.N("end", builtin.End, nil), map[string]graph.InputRef{"v": enginetest.R(graph.InputSource, builtin.MapItemField)}),
	})
	for range 2 {
		if _, err := seed.Start(t.Context(), engine.StartRequest{Graph: mapOver(body), Input: map[string]any{"items": []any{1}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	var children []durable.DurableTask
	if err := r.db.Where(map[string]any{"Awaited": true}).Order(engine.Asc("TaskID")).Find(&children).Error; err != nil || len(children) != 2 {
		t.Fatalf("seed children: %d, err=%v", len(children), err)
	}
	if err := r.db.Exec("UPDATE tb_graph_task SET Output=? WHERE TaskID=?", "{", children[0].TaskID).Error; err != nil {
		t.Fatal(err)
	}
	var log errorLog
	e := r.open(reg, slowOpts, time.Hour, &log)
	waitStatus(t, e, children[1].ParentTaskID, graph.SUCCEEDED)
	if !log.has(children[0].TaskID) || r.awaited(children[0].ParentTaskID) != 1 {
		t.Fatal("damaged result must be reported and remain pending for repair")
	}
}
