package enginetest

import (
	"fmt"
	"strconv"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/node/builtin"
)

// BranchID 返回分支节点名，也是最终输出的键。使用固定宽度，保证出边排序与编号一致。
func BranchID(i int) string { return fmt.Sprintf("b%06d", i) }

// BranchIndex 只接受本轮范围内的规范编号，不能把 b1、b000001 当成两个独立分支。
func BranchIndex(id string, width int) (int, error) {
	if len(id) == 7 && id[0] == 'b' {
		if i, err := strconv.Atoi(id[1:]); err == nil && i >= 0 && i < width && BranchID(i) == id {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unexpected branch %q (width %d)", id, width)
}

// WideFork 构建一个真实的 Parallel → N 个独立活动节点 → Merge(all) → End。
// 入口、分叉、汇合、结束均为内联节点。分支输出使用不同的值，能识别串写和错误绑定。
// width 至少为 2；Map 的子 Task 或多次执行同一节点都不能代替这个基准。
func WideFork(width int, workMS int64) graph.Graph {
	nodes := make([]graph.Node, 0, width+3)
	edges := make([]graph.Edge, 0, 2*width+1)
	out := make(map[string]graph.InputRef, width)
	nodes = append(nodes, N("fork", builtin.Parallel, nil))
	for i := range width {
		id := BranchID(i)
		nodes = append(nodes, N(id, OpType, OpInput{Set: map[string]any{"v": int64(i + 1)}, SleepMS: workMS}))
		edges = append(edges, E("fork", id), E(id, "join"))
		out[id] = R(id, "v")
	}
	nodes = append(nodes, N("join", builtin.Merge, builtin.MergeInput{Mode: "all"}),
		In(N("finish", builtin.End, nil), out))
	return G(nodes, append(edges, E("join", "finish"))...)
}

// CheckWideOutput 精确核对每个分支，不使用可能发生抵消的总和或抽样检查。
func CheckWideOutput(output map[string]any, width int) error {
	if len(output) != width {
		return fmt.Errorf("join fields=%d, want %d", len(output), width)
	}
	for i := range width {
		id := BranchID(i)
		if output[id] != int64(i+1) {
			return fmt.Errorf("join output %s=%v, want %d", id, output[id], i+1)
		}
	}
	return nil
}
