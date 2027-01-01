package durable_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// openMySQLTest 只连接显式配置的专用测试库，不迁移。子进程需要连接已存在在途任务的同一库。
func openMySQLTest(t *testing.T, env string) *rig {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skipf("set %s to a dedicated MySQL 8 test database", env)
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatal("expected a valid MySQL DSN with database name ending in _test")
	}
	cfg.ParseTime = true
	db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), engine.GormConfig())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &rig{t: t, db: db}
}

// requireEmpty 在首次启动测试引擎前排除已有数据，避免恢复其他任务。
func (r *rig) requireEmpty() {
	r.t.Helper()
	for _, table := range []string{"tb_graph_task", "tb_graph_run"} {
		if r.db.Migrator().HasTable(table) {
			var n int64
			if err := r.db.Table(table).Count(&n).Error; err != nil || n != 0 {
				r.t.Fatalf("expected empty %s: count=%d error=%v", table, n, err)
			}
		}
	}
}

// newMySQLRig 仅普通 MySQL 集成测试需要主动建表，多进程验收使用独立的无 DDL 账号。
func newMySQLRig(t *testing.T) *rig {
	t.Helper()
	r := openMySQLTest(t, "GRAPH_TEST_MYSQL_DSN")
	r.requireEmpty()
	if err := durable.Migrate(t.Context(), r.db); err != nil {
		t.Fatal(err)
	}
	return r
}

// deleteTasks 在引擎关闭后运行，仅删除本用例创建的任务及对应 Run。
func (r *rig) deleteTasks(ids []string) {
	if len(ids) == 0 {
		return
	}
	for _, table := range []string{"tb_graph_run", "tb_graph_task"} {
		if err := r.db.Exec("DELETE FROM "+table+" WHERE TaskID IN ?", ids).Error; err != nil {
			r.t.Error(err)
		}
	}
}

// TestMySQLSkipLocked 验证跳过队首行锁、整批回滚和逐行令牌递增。
func TestMySQLSkipLocked(t *testing.T) {
	r := newMySQLRig(t)
	db := r.db
	var ids []string
	t.Cleanup(func() { r.deleteTasks(ids) })

	// 暂停第一次候选查询，待三条记录均已提交、队首被独立事务锁住后再开始调度。
	ready := make(chan struct{})
	resume := sync.OnceFunc(func() { close(ready) })
	defer resume()
	if err := db.Callback().Query().Before("gorm:query").Register("test:hold_discovery", func(tx *gorm.DB) {
		if isDiscovery(tx) {
			<-ready
		}
	}); err != nil {
		t.Fatal(err)
	}
	// 前两批 UPDATE 实际都命中两行，分别模拟死锁错误和驱动少报一行。
	// 两次都必须整批回滚、退还额度；只有行数不符需要上报为数据库异常。
	var batches atomic.Int32
	if err := db.Callback().Update().After("gorm:update").Register("test:short_update", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if !ok || tx.Statement.Table != "tb_graph_run" || values["Status"] != graph.RUNNING || tx.RowsAffected != 2 {
			return
		}
		switch batches.Add(1) {
		case 1:
			tx.AddError(&driver.MySQLError{Number: 1213, Message: "injected deadlock"})
		case 2:
			tx.RowsAffected = 1
		}
	}); err != nil {
		t.Fatal(err)
	}
	var log errorLog
	var calls sync.Map
	var total atomic.Int64
	eng := r.open(counted(&calls, &total), durable.Options{Workers: 2, PollInterval: 20 * time.Millisecond}, 0, &log)
	for i := range 3 {
		rec, err := eng.Start(context.Background(), engine.StartRequest{Graph: opThenEnd("v")})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.TaskID)
		// 设置确定的领取顺序和不同的旧令牌，避免同一毫秒创建的任务顺序不确定。
		if err := db.Model(&durable.DurableRun{}).Where(map[string]any{"TaskID": rec.TaskID}).
			Updates(map[string]any{"AvailableAt": i + 1, "LeaseToken": i + 7}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 只锁住第一条 Run 的主键，避免按非唯一索引锁定相邻区间。
	var head durable.DurableRun
	if err := db.Where(map[string]any{"TaskID": ids[0]}).Take(&head).Error; err != nil {
		t.Fatal(err)
	}
	lock := db.Begin()
	if lock.Error != nil {
		t.Fatal(lock.Error)
	}
	defer lock.Rollback()
	if err := engine.Locking(lock).Where(map[string]any{"RunID": head.RunID}).Take(&durable.DurableRun{}).Error; err != nil {
		t.Fatal(err)
	}
	resume()
	for _, id := range ids[1:] {
		waitStatus(t, eng, id, graph.SUCCEEDED)
	}
	if batches.Load() != 3 || log.has("injected deadlock") || !log.has("locked 2 runs but updated 1") || total.Load() != 2 {
		t.Fatalf("expected two rollbacks then two executions: batches=%d executions=%d deadlock reported=%t",
			batches.Load(), total.Load(), log.has("injected deadlock"))
	}
	if err := lock.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	waitStatus(t, eng, ids[0], graph.SUCCEEDED)
	for i, id := range ids {
		var run durable.DurableRun
		if err := db.Where(map[string]any{"TaskID": id}).Take(&run).Error; err != nil {
			t.Fatal(err)
		}
		if run.LeaseToken != int64(8+i) || run.LostCount != 0 {
			t.Fatalf("task %s: token=%d lost=%d", id, run.LeaseToken, run.LostCount)
		}
	}
	if total.Load() != 3 {
		t.Fatalf("executions = %d, want 3", total.Load())
	}
}
