package kernel

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/node"
)

// externalWait 只用于活动节点本次访问，和内联 Controller 的 State 互斥。
// Keys 是当前订阅；Seen 在同一次访问的多次复查间保留，Early 只覆盖执行器
// 读取外部条件到提交等待结果之间的窗口。离开节点时随 State 一起清除。
type externalWait struct {
	Keys      []string         `json:"Keys,omitempty"`
	Seen      map[string]int64 `json:"Seen,omitempty"`
	Early     map[string]int64 `json:"Early,omitempty"`
	ExpiredAt int64            `json:"ExpiredAt,omitempty"` // 最近一次到期复查的调度时间
}

func (w *externalWait) load(r *engine.Run) error {
	if len(r.State) == 0 {
		return nil
	}
	return json.Unmarshal(r.State, w)
}

func (w *externalWait) store(r *engine.Run) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	r.State = raw
	return nil
}

// waitExternal 与 onWake 在同一 Task 的写回顺序内互斥。先收到信号时，
// 只有执行器实际返回的订阅与信号相交才复查，且多个提前信号合并为一次调度。
func (st *state) waitExternal(r *engine.Run, eff *node.Effect) error {
	var w externalWait
	if err := w.load(r); err != nil {
		return err
	}
	// 首次登记时截止时间可能刚刚过去，仍允许一次到期复查。复查后不能
	// 原样返回已经过期的截止时间，否则 immediate 会连续派发同一节点。
	if eff.DeadlineMS > 0 && eff.DeadlineMS <= w.ExpiredAt {
		return st.nodeFailed(r, st.c.node(r.NodeID), errors.New("wait deadline has already triggered"))
	}
	w.Keys = eff.WaitKeys
	recheck := false
	for _, key := range w.Keys {
		if version, ok := w.Early[key]; ok {
			w.accept(key, version)
			recheck = true
		}
	}
	w.Early = nil
	r.Status, r.WaitReason, r.AvailableAt = graph.WAITING, engine.WaitExternal, eff.DeadlineMS
	r.Error = ""
	st.save(r)
	if recheck {
		return st.recheck(r, &w)
	}
	return w.store(r)
}

func (w *externalWait) accept(key string, version int64) {
	if w.Seen == nil {
		w.Seen = make(map[string]int64)
	}
	// 普通通知只记录键存在，不能降低有序事件的去重水位。
	w.Seen[key] = max(version, w.Seen[key])
}

// onWake 不触碰汇合、调试或子任务等待。尚未执行的 PENDING 会直接读取最新条件；
// RUNNING 尚未声明本次订阅，暂存每个键的最新版本，不能打断正在执行的工作。
func (st *state) onWake(ev wake) error {
	matched := false
	for _, r := range st.list(graph.RUNNING, graph.WAITING) {
		if r.Status == graph.WAITING && r.WaitReason != engine.WaitExternal {
			continue
		}
		// 在写回时检查手动唤醒范围，避免先查快照再发信号期间节点已变化，
		// 也不向恰好使用同一个键的业务节点投递人工信号。
		if ev.waitingKind != "" && (r.Status != graph.WAITING || st.c.node(r.NodeID).Kind != ev.waitingKind) {
			continue
		}
		var w externalWait
		if err := w.load(r); err != nil {
			return err
		}
		if ev.version > 0 && ev.version <= max(w.Seen[ev.key], w.Early[ev.key]) {
			continue
		}
		if r.Status == graph.RUNNING {
			if _, ok := w.Early[ev.key]; ok && ev.version == 0 {
				continue
			}
			if w.Early == nil {
				w.Early = make(map[string]int64)
			}
			w.Early[ev.key] = ev.version
			if err := w.store(r); err != nil {
				return err
			}
			st.save(r)
			continue
		}
		if slices.Contains(w.Keys, ev.key) {
			matched = true
			w.accept(ev.key, ev.version)
			if err := st.recheck(r, &w); err != nil {
				return err
			}
		}
	}
	if ev.waitingKind != "" && !matched {
		return reject(engine.ErrConflict, "no matching node waiting for manual wake")
	}
	return nil
}

// 到期和外部事件竞争时，只处理当前仍在等待且已经到期的 Run。
func (st *state) onWakeDue() error {
	for _, r := range st.list(graph.WAITING) {
		if r.WaitReason != engine.WaitExternal || r.AvailableAt <= 0 || r.AvailableAt > st.nowMS() {
			continue
		}
		var w externalWait
		if err := w.load(r); err != nil {
			return err
		}
		w.ExpiredAt = st.nowMS()
		if err := st.recheck(r, &w); err != nil {
			return err
		}
	}
	return nil
}

// recheck 不重新进入图节点，保留 Seq、Attempt 和输入；显式暂停仍需 Resume。
func (st *state) recheck(r *engine.Run, w *externalWait) error {
	w.Keys = nil
	if err := w.store(r); err != nil {
		return err
	}
	r.WaitReason, r.AvailableAt = "", 0
	return st.visit(r)
}
