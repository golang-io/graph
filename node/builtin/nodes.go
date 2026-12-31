package builtin

import "github.com/golang-io/graph/node"

// Nodes 返回核心内置节点：内联节点 start、end、switch、merge、parallel、map、subgraph、stop_error、template，
// 以及活动节点 code、reduce、manual_wait。HTTPNode、LLMNode 由调用方按需追加注册。
//
// Nodes returns the core built-in nodes; optional nodes are registered by the caller.
func Nodes() []node.Node {
	return []node.Node{
		TemplateNode{},
		SwitchNode{},
		MergeNode{},
		ParallelNode{},
		MapNode{},
		StopErrorNode{},
		SubGraphNode{},
		CodeNode{},
		ReduceNode{},
		ManualWaitNode{},
		StartNode{},
		EndNode{},
	}
}
