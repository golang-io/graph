package durable

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// supportsSkipLocked 只在 MySQL/InnoDB 上尝试批量锁定。兼容 MySQL 协议的服务
// 不一定支持相同语法，使用不匹配任何行的查询验证锁子句和事务隔离级别。
// 无法确认能力时保留单行 CAS；不依赖具体数据库驱动或版本字符串。
func supportsSkipLocked(ctx context.Context, db *gorm.DB) bool {
	if db.Dialector.Name() != "mysql" {
		return false
	}
	db = db.WithContext(ctx)
	var storage string
	if err := db.Raw("SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?",
		(DurableRun{}).TableName()).Row().Scan(&storage); err != nil || !strings.EqualFold(storage, "InnoDB") {
		return false
	}
	return db.Transaction(func(tx *gorm.DB) error {
		return lockPending(tx).Model(&DurableRun{}).Select("RunID").Where("1 = 0").Find(&[]job{}).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted}) == nil
}

// lockPending 跳过其他事务已锁定的 Run，不等待队首记录释放。
func lockPending(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
}

// claimLocked 在一个短事务中锁定并更新至多 limit 个到期 Run。仅领取事务使用
// READ COMMITTED，避免默认 REPEATABLE READ 的范围扫描间隙锁阻塞其他实例插入待执行任务。
// 不锁 Task，不调用业务节点；只在提交成功后返回持有新令牌的任务。
// 仅将事务内查询、更新的可重试冲突标记为 contested，不把提交异常当作竞争未命中。
func (e *Engine) claimLocked(limit int) (jobs []job, contested bool, err error) {
	// BeginTx 的上下文一直有效到提交。等待连接、查询候选时允许 Close 取消，
	// 首次写入前解除关联，不能让正常关闭打断已经开始的 UPDATE 或 COMMIT。
	ctx, cancel := context.WithCancel(e.cfg.DB.Statement.Context)
	defer cancel()
	detach := context.AfterFunc(e.stop, cancel)
	defer detach()
	err = e.cfg.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := e.cfg.Now().UnixMilli()
		pending, err := scanPending(lockPending(tx), now, limit)
		if err != nil {
			contested = engine.Retryable(err)
			return err
		}
		// SKIP LOCKED 返回空集时无法区分无任务和记录均被锁定，按空队列处理，不额外查询。
		if len(pending) == 0 {
			return nil
		}
		ids := make([]string, len(pending))
		for i := range pending {
			ids[i] = pending[i].RunID
		}
		// 行锁持有到提交，令牌可在各行原值上独立递增。锁定后再计算租约，
		// 避免等待连接和查询的时间占用执行期。
		until := e.cfg.Now().Add(e.opt.LeaseDuration).UnixMilli()
		// 关闭已触发取消回调时，不能再把本批候选改为 RUNNING。
		if !detach() || e.stopping() {
			return nil
		}
		res := tx.Model(&DurableRun{}).
			Where(map[string]any{"RunID": ids, "EngineKind": engine.KindDurable, "Status": graph.PENDING}).
			Where(clause.Lte{Column: engine.Col("AvailableAt"), Value: now}).
			Updates(map[string]any{
				"Status": graph.RUNNING, "LeaseUntil": until,
				"LeaseToken": gorm.Expr("? + 1", engine.Col("LeaseToken")),
			})
		if res.Error != nil {
			contested = engine.Retryable(res.Error)
			return res.Error
		}
		if res.RowsAffected != int64(len(pending)) {
			return fmt.Errorf("durable: locked %d runs but updated %d", len(pending), res.RowsAffected)
		}
		for i := range pending {
			pending[i].LeaseToken++
			pending[i].LeaseUntil = until
		}
		jobs = pending
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		// 必须先让 Transaction 收到原始错误并回滚，再通知调度器短暂退避。
		if contested {
			return nil, true, nil
		}
		// 包括提交结果不确定的情况：不分发、不改走 CAS，可能已提交的行由租约恢复处理。
		return nil, false, err
	}
	return jobs, false, nil
}
