package example_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/node/builtin"
	"github.com/golang-io/graph/test/engine/enginetest"
)

// invocation 同时保留本次执行的真实身份和可跨引擎比较的业务数据。
// 不用 RunID 对齐不同执行：Merge(all) 后续路径由最先到达的 Run 承担。
type invocation struct {
	Key      node.RunKey
	Node     string
	Detail   string
	Activity bool
	Recheck  bool
}

// executionTrace 由同一轮的所有 worker 共享。只在记录时持锁，不串行执行业务节点。
type executionTrace struct {
	mu    sync.Mutex
	calls []invocation
	errs  []string
	after func(invocation) // 故障测试阻塞在落盘前，订单并发测试等待另一分支
}

func (tr *executionTrace) TaskChanged(string) {}

func (tr *executionTrace) EngineError(err error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.errs = append(tr.errs, err.Error())
}

// record 在执行器返回前冻结输入、输出和错误；忽略 map 的遍历顺序，保留列表顺序。
func (tr *executionTrace) record(call invocation, values ...any) {
	raw, err := json.Marshal(values)
	if err != nil {
		tr.EngineError(err)
		return
	}
	call.Detail = string(raw)
	tr.mu.Lock()
	tr.calls = append(tr.calls, call)
	tr.mu.Unlock()
	if call.Activity && tr.after != nil {
		tr.after(call)
	}
}

func (tr *executionTrace) snapshot(t *testing.T) []invocation {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.errs) != 0 {
		t.Fatalf("engine errors: %v", tr.errs)
	}
	return slices.Clone(tr.calls)
}

// tracedController 不比较并行 Map 中间 State 的到达顺序。将输入事件和输出分别计数：
// 最后一条到达的 Slot 可以变化，但每个 Slot 的载荷、派生请求及最终有序 Results 必须一致。
type tracedController struct {
	node.Controller
	trace *executionTrace
}

func (c tracedController) Control(ctx context.Context, in node.ControlInput) (node.NodeOutput, error) {
	out, err := c.Controller.Control(ctx, in)
	c.trace.record(invocation{Node: in.NodeID + "/event"}, in.Vars, in.Params, in.Event)
	result := out
	result.State = nil
	c.trace.record(invocation{Node: in.NodeID + "/result"}, result, fmt.Sprint(err))
	return out, err
}

// registry 保留原节点的 Spec、Inline 和控制器语义。HTTP/LLM 仅替换外部响应，
// 使原图上的成功路径也可离线比较，绝不向样例 URL 或真实模型发送请求。
func (tr *executionTrace) registry(t *testing.T) *node.Registry {
	t.Helper()
	http := enginetest.FuncNode{NodeSpec: builtin.HTTPNode{}.Spec(), Exec: func(context.Context, node.NodeInput) (node.NodeOutput, error) {
		return node.Continue(map[string]any{"Status": int64(200), "OK": true, "Body": "fixture"}, ""), nil
	}}
	llm := builtin.LLMNode{Invoke: func(_ context.Context, _ node.NodeInput, in builtin.LLMInput) (string, error) {
		if in.Context != int64(200) {
			return "", fmt.Errorf("unexpected HTTP status in LLM input: %v", in.Context)
		}
		return "fixture", nil
	}}
	all := append(builtin.Nodes(), http, llm)
	for i, n := range all {
		if ctrl, ok := n.(node.Controller); ok {
			all[i] = tracedController{ctrl, tr}
			continue
		}
		exec, spec := n.(node.Executor), n.Spec()
		all[i] = enginetest.FuncNode{NodeSpec: spec, Exec: func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
			// Merge 的 First 引用不在 Vars 里；记录实际读取的来源和值，不为测试额外查询。
			var reads []any
			if lookup := in.Lookup; lookup != nil {
				in.Lookup = func(ref graph.InputRef) (any, bool) {
					value, ok := lookup(ref)
					reads = append(reads, []any{ref, value, ok})
					return value, ok
				}
			}
			out, err := exec.Execute(ctx, in)
			result := out
			if out.Effect != nil && out.Effect.Kind == node.EffectWait {
				// manual:RunID:Seq 是本次执行的局部键，不能从执行器真实返回值中删除。
				effect := *out.Effect
				effect.WaitKeys = slices.DeleteFunc(slices.Clone(effect.WaitKeys), func(key string) bool {
					return key == builtin.ManualWaitKey(in.Key)
				})
				result.Effect = &effect
			}
			tr.record(invocation{Key: in.Key, Node: in.NodeID, Activity: !spec.Inline, Recheck: len(in.WakeVersions) != 0},
				spec.ID, in.Vars, in.Params, in.WakeVersions, reads, result, fmt.Sprint(err))
			return out, err
		}}
	}
	reg, err := node.NewRegistry(all...)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// observation 是业务事件的多重集合。按子任务输入和 Slot 区分重复使用同一个节点名的循环体。
// 同一内容出现两次会被计为两次，而不是被覆盖。保留出口、错误及所有动态输出。
type observation map[string]int

func (o observation) compare(t *testing.T, actual observation) {
	t.Helper()
	for key, n := range o {
		if got := actual[key]; got != n {
			t.Fatalf("missing or changed: want=%d got=%d %.600s", n, got, key)
		}
	}
	for key, n := range actual {
		if o[key] != n {
			t.Fatalf("unexpected execution: count=%d %.600s", n, key)
		}
	}
}

// activityKeys 检查真实执行身份。手动等待被匹配信号唤醒时允许同一次访问再检查一次；
// 强制退出产生的那一次未落盘调用由接管测试单独核验，不在这里放宽去重条件。
func activityKeys(t *testing.T, calls []invocation, owners map[string]string) map[string]int64 {
	t.Helper()
	seen := map[string]invocation{}
	counts := map[string]int64{}
	for _, call := range calls {
		if !call.Activity {
			continue
		}
		k := call.Key
		id := k.IdempotencyKey()
		if id == "" || k.Seq < 1 || k.Attempt != 1 || k.TaskID == "" || owners[k.RunID] != k.TaskID {
			t.Fatalf("invalid activity identity: %s %+v", call.Node, k)
		}
		prev, exists := seen[id]
		if exists != call.Recheck || (exists && (prev.Recheck || prev.Node != call.Node)) {
			t.Fatalf("duplicate activity or invalid wake: %s %+v", call.Node, k)
		}
		seen[id] = call
		counts[k.RunID]++
	}
	return counts
}

var _ engine.Observer = (*executionTrace)(nil)
