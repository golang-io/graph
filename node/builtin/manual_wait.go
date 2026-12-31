package builtin

import (
	"context"
	"errors"
	"strings"

	"github.com/golang-io/graph/node"
)

// ManualWait 是显式允许从运行详情手动唤醒的活动节点，不代表业务授权。
const ManualWait = "manual_wait"

// ManualWaitInput 允许从上游输出绑定业务可识别的键；留空时只能按本次访问唤醒。
type ManualWaitInput struct {
	WaitKey string `json:"WaitKey,omitempty" title:"唤醒键（可选，同键同时唤醒）" bind:""`
}

// Validate 保留内部访问键的命名空间，避免配置的字符串冒充另一分支。
func (p ManualWaitInput) Validate() error {
	if p.WaitKey != "" && (!node.ValidWaitKey(p.WaitKey) || strings.HasPrefix(p.WaitKey, "manual:")) {
		return errors.New("WaitKey 不能含首尾空白或使用 manual: 前缀")
	}
	return nil
}

// ManualWaitNode 在本次访问收到人工信号后才产生输出。
type ManualWaitNode struct{}

// Spec 通过标准节点目录提供画布配置，无需为该节点单独实现渲染器。
func (ManualWaitNode) Spec() node.NodeSpec {
	return node.WithOutput[struct {
		State string `json:"State"`
	}](node.WithParams(node.NodeSpec{
		ID: ManualWait, Name: "手动等待", Description: "按唤醒键或在运行详情中唤醒，不用于业务授权",
		Group: "control", GroupLabel: "控制", Icon: "pause", Tone: "amber", Endpoints: node.DefaultEndpoints(),
	}, ManualWaitInput{}))
}

// ManualWaitKey 绑定当前分支及节点访问序号，旧页面的请求不能放行下一次等待。
func ManualWaitKey(key node.RunKey) string {
	return "manual:" + key.IdempotencyKey()
}

// Execute 首次登记等待，重新执行时只接受内核已匹配的本次访问信号。
func (ManualWaitNode) Execute(_ context.Context, in node.NodeInput) (node.NodeOutput, error) {
	cfg, err := node.Params[ManualWaitInput](in.Params)
	if err != nil {
		return node.NodeOutput{}, err
	}
	// 显式键用于外部回调。控制台始终按 RunID + Seq 操作，即使多个分支配置了同一个键。
	keys := []string{ManualWaitKey(in.Key)}
	if cfg.WaitKey != "" {
		keys = append(keys, cfg.WaitKey)
	}
	for _, key := range keys {
		if _, ok := in.WakeVersions[key]; ok {
			return node.Continue(map[string]any{"State": "已唤醒"}, ""), nil
		}
	}
	return node.WaitFor(keys...), nil
}
