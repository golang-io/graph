package kernel

import (
	"maps"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/node"
)

// 本文件收拢扇出（fork）与多入边汇合（Merge）推进：
//   - 节点命中多条出边时，为每条出边派生一条分支 Run 并逐条向目标节点推进；
//   - 目标节点为多入边 Merge 节点时，按该节点自身的入边就绪状态与 Mode（any / all）门控：
//     all 模式等待该节点的全部入边到达后合并输出并执行一次；
//     any 模式在首条入边到达时立即执行，并跳过仅通向该 Merge 的其余在途分支，后续迟到入边直接忽略。

// fork 在节点命中多条出边时为每条出边创建分支 Run 并逐条进入目标节点。
// 先将全部分支 Run 置入状态表，再依次推进，确保内联分支同步到达终点或触发 Merge(any) 时能完整感知同批兄弟分支。
func (st *state) fork(r *engine.Run, outs []graph.Edge) error {
	r.Status = graph.SUCCEEDED
	st.save(r)
	children := make([]*engine.Run, len(outs))
	for i, e := range outs {
		children[i] = st.branch(r, e, maps.Clone(r.Outputs))
	}
	for i, e := range outs {
		if graph.IsTerminal(st.task.Status) || children[i].Status != graph.PENDING {
			continue
		}
		if err := st.enter(children[i], e.ToNode(), e.ID); err != nil {
			return err
		}
	}
	return nil
}

// branch 新建从父 Run p 沿出边 e 派生的分支 Run，outs 为分支初始节点输出（调用方已克隆）。
func (st *state) branch(p *engine.Run, e graph.Edge, outs engine.Outputs) *engine.Run {
	if outs == nil {
		outs = engine.Outputs{}
	}
	child := &engine.Run{
		RunID: st.env.newID(), TaskID: p.TaskID, EngineKind: p.EngineKind,
		NodeID: e.ToNode(), FromEdgeID: e.ID,
		Outputs: outs, Status: graph.PENDING,
		// Merge(any) 可能在 enter 前跳过此分支。先用创建时间填充 StartedAt，
		// 避免向严格模式的 MySQL 写入零日期；实际进入节点时由 enter 重设时间和访问计数。
		StartedAt: st.now, CreatedAt: st.now,
	}
	st.insert(child)
	return child
}

// arrive 处理 Run r 经由入边 r.FromEdgeID 到达多入边汇合节点（Merge）。
//   - 若该汇合节点此前已被触发（any 模式下首条边已放行），当前分支直接置为 SKIPPED；
//   - 若是首条到达该节点的入边：解析有效 Mode（含上游动态绑定与调试注入），
//     any 模式立即跳过其余仅通向该节点的分支并执行本节点，all 模式进入 WAITING(join) 等待其余入边；
//   - 若已有 WAITING(join) 的 Run 在等待该节点：登记本条入边的输出，全部入边到齐后合并输出并执行一次该节点。
func (st *state) arrive(r *engine.Run, inEdges []graph.Edge) error {
	joinID := r.NodeID
	via := r.FromEdgeID
	waiter, triggered := st.joinState(joinID, r.RunID)
	if triggered {
		r.NodeID = edgeSourceNode(inEdges, via, r.NodeID)
		st.skip(r)
		// 迟到分支可能是最后一条活跃路径。
		st.finishIfIdle()
		return nil
	}
	if waiter == nil {
		if st.resolveJoinMode(joinID, r.Outputs) == node.JoinAny {
			st.skipLosers(joinID, r.RunID)
			return st.visit(r)
		}
		r.Status, r.WaitReason = graph.WAITING, engine.WaitJoin
		r.Arrivals = map[string]engine.Outputs{via: maps.Clone(r.Outputs)}
		st.save(r)
		return nil
	}

	// 已有 waiter 首次接收入边才复制。当前 Apply 内新建或已登记过入边的
	// waiter 使用自己的 Arrivals，同批后续分支可直接追加，不修改输入快照。
	if !st.seen[waiter.RunID] {
		waiter.Arrivals = maps.Clone(waiter.Arrivals)
	}
	if waiter.Arrivals == nil {
		waiter.Arrivals = map[string]engine.Outputs{}
	}
	waiter.Arrivals[via] = maps.Clone(r.Outputs)
	st.save(waiter)

	// 后续到达的分支已将输出交由 waiter 汇合，自身的 NodeID 保持在入边来源节点，
	// 避免在 waiter 尚未执行完成前出现 NodeID=joinID 且 Status=SUCCEEDED 的记录。
	r.NodeID = edgeSourceNode(inEdges, via, r.NodeID)
	r.Status = graph.SUCCEEDED
	st.save(r)

	// 数量不足时不必逐边检查；齐备时仍核对每条边，不能只凭数量放行。
	if len(waiter.Arrivals) < len(inEdges) {
		return nil
	}
	for _, edge := range inEdges {
		if _, ok := waiter.Arrivals[edge.ID]; !ok {
			return nil
		}
	}
	waiter.Outputs = mergeArrivals(waiter.Arrivals)
	st.ownOutputs[waiter.RunID] = true
	clearJoin(waiter)
	waiter.StartedAt = st.now
	st.save(waiter)
	return st.visit(waiter)
}

func edgeSourceNode(inEdges []graph.Edge, edgeID, fallback string) string {
	for _, e := range inEdges {
		if e.ID == edgeID {
			return e.FromNode()
		}
	}
	return fallback
}

// resolveJoinMode 解析汇合节点在运行期的有效 Mode（any / all）：
// 合并上游动态绑定与调试注入，未覆盖时回落到节点静态声明（Registry.JoinMode）。
func (st *state) resolveJoinMode(nodeID string, outs engine.Outputs) string {
	n := st.c.node(nodeID)
	inj := st.task.Policy.Debug.InjectFor(nodeID)
	if (inj != nil && len(inj.Vars) > 0) || hasDynamicInput(n.Inputs) {
		vars, _ := projectNodeInputs(st.c.reg, n, st.task.Input, outs, inj)
		params := resolveNodeParams(st.c.reg, n, vars, inj)
		if d, ok := params.(node.JoinModeDeclarer); ok {
			if mode := d.JoinMode(); mode != "" {
				return mode
			}
		}
	}
	if mode := st.c.reg.JoinMode(n); mode != "" {
		return mode
	}
	return node.JoinAll
}

func hasDynamicInput(inputs map[string]graph.InputRef) bool {
	for _, ref := range inputs {
		if ref.From != "" {
			return true
		}
	}
	return false
}

// joinState 一次遍历区分已触发的汇合与尚在收集入边的 waiter。
// 触发记录优先；选择 waiter 时保留原先按 RunID 升序取第一条的规则，无需排序。
func (st *state) joinState(nodeID, excludeRunID string) (waiter *engine.Run, triggered bool) {
	for _, other := range st.runs {
		if other.RunID == excludeRunID {
			continue
		}
		if other.Outputs[nodeID] != nil {
			return nil, true
		}
		// Seq=0 的预建分支还未进入节点，不参与门控。
		if other.NodeID != nodeID || other.Seq == 0 {
			continue
		}
		switch other.Status {
		case graph.PENDING, graph.RUNNING:
			return nil, true
		case graph.SUCCEEDED:
			// 自定义汇合直接 Finish 时只设置 Output（即使为空对象），不会写 Outputs[nodeID]。
			if other.Output != nil {
				return nil, true
			}
		case graph.WAITING:
			if other.WaitReason != engine.WaitJoin {
				return nil, true
			}
			if waiter == nil || other.RunID < waiter.RunID {
				waiter = other
			}
		}
	}
	return waiter, false
}

// skipLosers 在 Merge(any) 首条入边触发后，将所有仅通向该汇合节点的其余未结束 Run 置为 SKIPPED 并取消其子 Task。
func (st *state) skipLosers(joinNodeID, winnerRunID string) {
	var outEdges map[string][]graph.Edge
	var memo map[string]bool
	for _, other := range st.list(engine.Live...) {
		if other.RunID == winnerRunID {
			continue
		}
		if outEdges == nil {
			outEdges = st.c.allOutEdges()
			memo = map[string]bool{}
		}
		if onlyLeadsToMemo(outEdges, other.NodeID, joinNodeID, memo) {
			st.skip(other)
		}
	}
}

// clearJoin 清空 Run 上的汇合等待字段。
func clearJoin(r *engine.Run) {
	r.WaitReason, r.Arrivals = "", nil
}
