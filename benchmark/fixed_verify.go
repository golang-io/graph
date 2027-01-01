package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/test/engine/enginetest"
	"gorm.io/gorm"
)

// pageSize 同时限制预装、核验和清理的单批行数。百万积压在核验前完整保留。
const pageSize = 500

// ready 必须在第一条领取 SQL 前执行，确认本轮真有 N 条可领取记录。
// 对 fork 保存分支与 Run 的原始映射，汇合时承担等待的那条 Run 最终会移动到 End。
func (w *workset) ready(db *gorm.DB) error {
	var n int64
	if err := db.Model(&durable.DurableRun{}).
		Where("EngineKind=? AND Status=? AND AvailableAt<=? AND LeaseToken=0 AND LostCount=0 AND Result IS NULL",
			engine.KindDurable, graph.PENDING, time.Now().UnixMilli()).Count(&n).Error; err != nil {
		return err
	}
	if n != int64(len(w.seen)) {
		return fmt.Errorf("放行前到期 Run=%d，期望 %d", n, len(w.seen))
	}
	if w.scenario == "fork" {
		return w.checkBranches(db, true)
	}
	return nil
}

// checkBranches 流式读取窄列，不将十万条 Run 的 Outputs/Arrivals 再读进压测进程。
func (w *workset) checkBranches(db *gorm.DB, before bool) error {
	rows, err := db.Raw(`SELECT RunID,NodeID,Status,LeaseToken,LostCount,LeaseUntil,Result IS NULL,
		Attempt,Arrivals IS NULL FROM tb_graph_run WHERE TaskID=? AND EngineKind=?`, w.parent, engine.KindDurable).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	var root, finish, branches int
	var winner string
	for rows.Next() {
		var id, nodeID, status string
		var token, lost, until, attempt int64
		var clean, merged bool
		if err := rows.Scan(&id, &nodeID, &status, &token, &lost, &until, &clean, &attempt, &merged); err != nil {
			return err
		}
		if !clean || !merged || lost != 0 || until != 0 || attempt != 1 {
			return fmt.Errorf("分支状态残留: run=%s node=%s", id, nodeID)
		}
		if nodeID == "fork" && token == 0 && status == string(graph.SUCCEEDED) {
			root++
			continue
		}
		if before {
			i, err := enginetest.BranchIndex(nodeID, w.branches)
			if err != nil || token != 0 || status != string(graph.PENDING) || w.branchRuns[i] != "" {
				return fmt.Errorf("无效初态: run=%s node=%s", id, nodeID)
			}
			w.branchRuns[i] = id
		} else {
			if token != 1 || status != string(graph.SUCCEEDED) {
				return fmt.Errorf("分支未成功或重复领取: run=%s status=%s token=%d", id, status, token)
			}
			if nodeID == "finish" {
				winner = id
				finish++
			} else if i, err := enginetest.BranchIndex(nodeID, w.branches); err != nil || w.branchRuns[i] != id {
				return fmt.Errorf("分支归属不符: run=%s node=%s", id, nodeID)
			}
		}
		branches++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if root != 1 || branches != w.branches || (!before && finish != 1) {
		return fmt.Errorf("分支数异常: root=%d branches=%d finish=%d", root, branches, finish)
	}
	if !before {
		for _, id := range w.branchRuns {
			if id == winner {
				return nil
			}
		}
		return errors.New("完成汇合的 Run 不属于初始分支")
	}
	return nil
}

// checkPairs 按确定的主键范围逐行复核历史与独立任务，不能用总数抵消漏行或多行。
// 两个输出分别来自 Task.Input 和执行器收到的身份，二者必须同时匹配 Task 和 Run 的主键。
func (w *workset) checkPairs(db *gorm.DB, first, count int, owner string) error {
	for pos := first; pos < first+count; pos += pageSize {
		n := min(pageSize, first+count-pos)
		lo, _ := w.pair(pos)
		hi, _ := w.pair(pos + n - 1)
		var pairs []struct{ TaskID, RunID string }
		err := db.Raw(`SELECT t.TaskID,r.RunID FROM tb_graph_task t JOIN tb_graph_run r ON r.TaskID=t.TaskID
			WHERE t.TaskID BETWEEN ? AND ? AND t.GraphID=? AND t.EngineKind=? AND r.EngineKind=?
			AND t.Status=? AND r.Status=? AND t.FinishedAt IS NOT NULL AND r.NodeID='finish'
			AND r.LeaseToken=1 AND r.LostCount=0 AND r.Attempt=1 AND r.LeaseUntil=0 AND r.Result IS NULL
			AND JSON_UNQUOTE(JSON_EXTRACT(t.Output,'$.v'))=t.TaskID
			AND JSON_UNQUOTE(JSON_EXTRACT(t.Output,'$.id'))=t.TaskID
			AND JSON_UNQUOTE(JSON_EXTRACT(r.Output,'$.v'))=t.TaskID
			ORDER BY t.TaskID`, lo, hi, owner, engine.KindDurable, engine.KindDurable, graph.SUCCEEDED, graph.SUCCEEDED).
			Scan(&pairs).Error
		if err != nil {
			return err
		}
		if len(pairs) != n {
			return fmt.Errorf("核验失败 [%s,%s]: 匹配 %d/%d", lo, hi, len(pairs), n)
		}
		for j, p := range pairs {
			tid, rid := w.pair(pos + j)
			if p.TaskID != tid || p.RunID != rid {
				return fmt.Errorf("主键不符: got %+v want %s/%s", p, tid, rid)
			}
		}
	}
	return nil
}

// verifyAll 只在执行池已关闭后调用，所有核验通过前不做删除。
func (w *workset) verifyAll(db *gorm.DB) error {
	for i, seen := range w.seen {
		if !seen || (w.scenario == "backlog" && !w.committed[i]) {
			return fmt.Errorf("缺失执行或提交: %d", i)
		}
	}
	if err := w.checkPairs(db, 0, w.history, w.owner+"-history"); err != nil {
		return err
	}
	if w.scenario == "backlog" {
		return w.checkPairs(db, w.history, int(w.count), w.owner)
	}
	var task durable.DurableTask
	if err := db.Select("Output", "Version").Where(map[string]any{
		"TaskID": w.parent, "GraphID": w.owner, "EngineKind": engine.KindDurable, "Status": graph.SUCCEEDED,
	}).Take(&task).Error; err != nil {
		return err
	}
	if task.Version != int64(w.branches+1) {
		return fmt.Errorf("Task.Version=%d，期望 %d", task.Version, w.branches+1)
	}
	if err := enginetest.CheckWideOutput(task.Output, w.branches); err != nil {
		return err
	}
	return w.checkBranches(db, false)
}

// cleanup 只删除已完整核验的本轮终态数据。宽图先分批删 Run，最后删 Task；
// 不使用 TRUNCATE，不接受清理上一次异常运行的 GraphID。
func (w *workset) cleanup(db *gorm.DB) error {
	if w.scenario == "fork" {
		for left := w.branches + 1; left > 0; left -= pageSize {
			n := min(left, pageSize)
			res := db.Exec(`DELETE FROM tb_graph_run WHERE TaskID=? AND EngineKind=? AND Status=?
				AND EXISTS (SELECT 1 FROM tb_graph_task WHERE TaskID=? AND GraphID=? AND Status=?)
				ORDER BY RunID LIMIT ?`, w.parent, engine.KindDurable, graph.SUCCEEDED, w.parent, w.owner, graph.SUCCEEDED, n)
			if res.Error != nil || res.RowsAffected != int64(n) {
				return fmt.Errorf("清理分支 %d/%d: %v", res.RowsAffected, n, res.Error)
			}
		}
		res := db.Exec("DELETE FROM tb_graph_task WHERE TaskID=? AND GraphID=? AND Status=?", w.parent, w.owner, graph.SUCCEEDED)
		if res.Error != nil || res.RowsAffected != 1 {
			return fmt.Errorf("清理父任务 %d/1: %v", res.RowsAffected, res.Error)
		}
	}
	for pos := 0; pos < w.history+int(w.count); pos += pageSize {
		n := min(pageSize, w.history+int(w.count)-pos)
		ids := make([]string, n)
		for j := range ids {
			ids[j], _ = w.pair(pos + j)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			res := tx.Exec(`DELETE r,t FROM tb_graph_task t JOIN tb_graph_run r ON r.TaskID=t.TaskID
				WHERE t.TaskID IN ? AND t.GraphID IN ? AND t.Status=? AND r.Status=?`,
				ids, []string{w.owner, w.owner + "-history"}, graph.SUCCEEDED, graph.SUCCEEDED)
			if res.Error != nil || res.RowsAffected != int64(n*2) {
				return fmt.Errorf("清理任务 %d/%d: %v", res.RowsAffected, n*2, res.Error)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	var remains bool
	if err := db.Raw(`SELECT EXISTS(SELECT 1 FROM tb_graph_task) OR EXISTS(SELECT 1 FROM tb_graph_run)`).Row().Scan(&remains); err != nil {
		return err
	}
	if remains {
		return errors.New("本轮结束后专用库仍有记录")
	}
	return nil
}
