package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-io/graph"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 本文件是 immediate、durable 与 service 共用的执行表访问（tb_graph_task / tb_graph_run）。
// 所有条件、排序、更新都用 map / clause 生成，列名由 GORM 加引号
// （PostgreSQL 会把未加引号的大驼峰标识符折叠为小写）。
//
// Shared access to the execution tables; identifiers are always quoted by GORM.

// Col 返回列标识符。
func Col(name string) clause.Column { return clause.Column{Name: name} }

// Desc 返回倒序排序项。
func Desc(name string) clause.OrderByColumn {
	return clause.OrderByColumn{Column: Col(name), Desc: true}
}

// Asc 返回正序排序项。
func Asc(name string) clause.OrderByColumn { return clause.OrderByColumn{Column: Col(name)} }

// Live 是未结束的 Run 状态。
var Live = []graph.StatusCode{graph.PENDING, graph.RUNNING, graph.WAITING}

// StatusIn 生成 Status IN (...) 条件。
func StatusIn(statuses ...graph.StatusCode) clause.IN {
	values := make([]any, len(statuses))
	for i, s := range statuses {
		values[i] = s
	}
	return clause.IN{Column: Col("Status"), Values: values}
}

// Locking 返回加行锁的查询；SQLite 不支持 FOR UPDATE，由单写事务（_txlock=immediate）保证串行。
func Locking(db *gorm.DB) *gorm.DB {
	if db.Dialector.Name() == "sqlite" {
		return db
	}
	return db.Clauses(clause.Locking{Strength: "UPDATE"})
}

// notFound 把 gorm.ErrRecordNotFound 转为 ErrNotFound。
func notFound(err error, what string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("%w: %s", ErrNotFound, what)
	}
	return err
}

// LoadTask 读取 Task；withGraph 为 false 时不读取图快照列（推进路径只需要策略与标记）。
func LoadTask(db *gorm.DB, taskID string, withGraph bool) (*Task, error) {
	var t Task
	q := db.Where(map[string]any{"TaskID": taskID})
	if !withGraph {
		q = q.Omit("Graph")
	}
	if err := q.Take(&t).Error; err != nil {
		return nil, notFound(err, "task "+taskID)
	}
	return &t, nil
}

// LoadRuns 读取 Task 的所有 Run，按 RunID 排序。
func LoadRuns(db *gorm.DB, taskID string) ([]Run, error) {
	var runs []Run
	err := db.Where(map[string]any{"TaskID": taskID}).Order(Asc("RunID")).Find(&runs).Error
	return runs, err
}

// Owns 报告 Task 是否属于该引擎。
func Owns(db *gorm.DB, kind, taskID string) (bool, error) {
	var n int64
	err := db.Model(&Task{}).Where(map[string]any{"TaskID": taskID, "EngineKind": kind}).Count(&n).Error
	return n > 0, err
}

// readTx 在同一个只读事务中执行多次查询，保证读取到一致的数据库快照（避免分步裸读导致状态撕裂）。
// 若调用方已处于事务中则直接复用当前事务连接；SQLite 使用 ReadOnly 事务以建立 WAL 一致性读快照（且不触发 _txlock=immediate 写锁），
// 其他数据库使用 REPEATABLE READ 只读事务。
//
// readTx runs fn inside a consistent read-only transaction, reusing db if already in a transaction.
func readTx(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	if db.Statement != nil {
		if _, ok := db.Statement.ConnPool.(gorm.TxCommitter); ok {
			return fn(db)
		}
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if db.Dialector.Name() != "sqlite" {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return db.Transaction(fn, opts)
}

// ListTasks 按 StartedAt 倒序列出本引擎的根 Task（子 Task 通过 ParentTaskID 访问）。
// q.After 非空时，若 q.AfterAt 已由上层前置解析则直接按 (q.AfterAt, q.After) 过滤；
// 否则在表内解析 q.After 的 StartedAt，游标不存在时返回 ErrNotFound，绝不静默跳过条件返回第一页。
//
// ListTasks lists root tasks of kind ordered by (StartedAt DESC, TaskID DESC).
func ListTasks(db *gorm.DB, kind string, q ListQuery) ([]TaskSummary, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	q.After = strings.TrimSpace(q.After)
	query := db.Model(&Task{}).Where(map[string]any{"EngineKind": kind, "ParentTaskID": ""})
	if q.GraphID != "" {
		query = query.Where(map[string]any{"GraphID": q.GraphID})
	}
	if q.Status != "" {
		query = query.Where(map[string]any{"Status": q.Status})
	}
	if q.After != "" {
		afterAt := q.AfterAt
		if afterAt.IsZero() {
			var after Task
			if err := db.Select("StartedAt").Where(map[string]any{"TaskID": q.After}).Take(&after).Error; err != nil {
				return nil, notFound(err, "task "+q.After)
			}
			afterAt = after.StartedAt
		}
		query = query.Where(clause.Or(
			clause.Lt{Column: Col("StartedAt"), Value: afterAt},
			clause.And(clause.Eq{Column: Col("StartedAt"), Value: afterAt}, clause.Lt{Column: Col("TaskID"), Value: q.After}),
		))
	}
	var out []TaskSummary
	err := query.Order(clause.OrderBy{Columns: []clause.OrderByColumn{Desc("StartedAt"), Desc("TaskID")}}).Limit(limit).Find(&out).Error
	return out, err
}

// LoadSnapshot 在同一个只读事务中从表里读取 Task 最新快照（Task + Run），避免并发写回提交导致状态撕裂。
//
// LoadSnapshot reads Task and Runs inside a single read-only transaction.
func LoadSnapshot(db *gorm.DB, taskID string) (TaskSnapshot, error) {
	var t *Task
	var runs []Run
	err := readTx(db, func(tx *gorm.DB) error {
		var err error
		t, err = LoadTask(tx, taskID, true)
		if err != nil {
			return err
		}
		// Snapshot 已统一按 RunID 排序。此处不要求数据库再排序，避免按主键扫描无关任务。
		return tx.Where(map[string]any{"TaskID": taskID}).Find(&runs).Error
	})
	if err != nil {
		return TaskSnapshot{}, err
	}
	return Snapshot(*t, runs), nil
}

// UpdateTask 只更新已创建 Task 的可变状态。图、输入、父子身份及起始时间随首次插入确定，
// 后续写回不再序列化这些列。调用方可通过 Omit 排除本次事件不会改变的控制字段。
func UpdateTask(tx *gorm.DB, t *Task) error {
	fields := []string{"Version", "Status", "Paused", "Policy"}
	if graph.IsTerminal(t.Status) {
		fields = append(fields, "Output", "Error", "FinishedAt")
	}
	// 显式 Select 使恢复时的 Paused=false、终态的空输出等零值同样能写入。
	return tx.Model(t).Select(fields).Updates(t).Error
}

// SortRuns 按 RunID（UUID v7，时间有序）排序，快照使用同一顺序。
func SortRuns(runs []Run) {
	slices.SortFunc(runs, func(x, y Run) int { return strings.Compare(x.RunID, y.RunID) })
}

// Snapshot 组装快照；runs 会被排序。Runs 保证非 nil，HTTP 与 SSE 输出空数组而非 null。
func Snapshot(task Task, runs []Run) TaskSnapshot {
	SortRuns(runs)
	if runs == nil {
		runs = []Run{}
	}
	return TaskSnapshot{Task: task, Runs: runs}
}

// sameWatchState 比较两次轮询快照的调度状态是否相同（Task 状态与写回计数、各 Run 的状态与节点位置）。
// 直接比较结构体字段，不做字符串格式化拼接。
func sameWatchState(a, b TaskSnapshot) bool {
	if a.Task.TaskID == "" || a.Task.Version != b.Task.Version || a.Task.Status != b.Task.Status || len(a.Runs) != len(b.Runs) {
		return false
	}
	for i := range a.Runs {
		x, y := &a.Runs[i], &b.Runs[i]
		if x.RunID != y.RunID || x.Status != y.Status || x.NodeID != y.NodeID || x.Seq != y.Seq {
			return false
		}
	}
	return true
}

// PollWatch 按 interval 轮询，状态变化时推送一份完整快照；第一份总是推送。
// 推送终态快照后、ctx 结束时或读取失败时关闭 channel。
func PollWatch(ctx context.Context, interval time.Duration, load func(context.Context) (TaskSnapshot, error)) <-chan TaskSnapshot {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	ch := make(chan TaskSnapshot)
	go func() {
		defer close(ch)
		timer := time.NewTimer(0)
		defer timer.Stop()
		var last TaskSnapshot
		for first := true; ; first = false {
			if !first {
				timer.Reset(interval)
			}
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			snap, err := load(ctx)
			if err != nil {
				return
			}
			if sameWatchState(last, snap) {
				continue
			}
			last = snap
			select {
			case ch <- snap:
			case <-ctx.Done():
				return
			}
			if graph.IsTerminal(snap.Task.Status) {
				return
			}
		}
	}()
	return ch
}
