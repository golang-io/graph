package api_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
)

// TestWakeTask 以控制台示例验证：精确唤醒一条分支后，另一条仍须等到自己的回调。
func TestWakeTask(t *testing.T) {
	rt := startTestRuntime(t)
	for _, kind := range []string{engine.KindImmediate, engine.KindDurable} {
		t.Run(kind, func(t *testing.T) {
			c := newClient(t, rt, "/api")
			var task engine.Receipt
			body := fmt.Sprintf(`{"GraphID":"demo_wait_wake","Engine":%q,"Policy":{"ExecutionMode":"parallel"}}`, kind)
			c.call(http.MethodPost, "/tasks", body, http.StatusAccepted, &task)
			snap := c.waitTask(task.TaskID, graph.WAITING)
			path := "/tasks/" + task.TaskID + "/wake"
			waiting := map[string]engine.Run{}
			for _, run := range snap.Runs {
				if run.WaitReason == engine.WaitExternal {
					waiting[run.NodeID] = run
				}
			}
			a := waiting["waitA"]
			if a.RunID == "" || waiting["waitB"].RunID == "" {
				t.Fatalf("missing waits: %+v", snap.Runs)
			}
			c.call(http.MethodPost, path, `{}`, http.StatusBadRequest, nil)
			c.call(http.MethodPost, path, `{"WaitKey":"manual:invalid"}`, http.StatusBadRequest, nil)
			c.call(http.MethodPost, path, `{"WaitKey":"ready:A","RunID":"r","Seq":1}`, http.StatusBadRequest, nil)
			c.call(http.MethodPost, path, `{"WaitKey":"ready:C"}`, http.StatusConflict, nil)
			visit := fmt.Sprintf(`{"RunID":%q,"Seq":%d}`, a.RunID, a.Seq)
			c.call(http.MethodPost, path, visit, http.StatusAccepted, nil)
			c.waitTask(task.TaskID, graph.WAITING)
			c.call(http.MethodPost, path, visit, http.StatusConflict, nil)
			c.call(http.MethodPost, path, `{"WaitKey":"ready:B"}`, http.StatusAccepted, nil)
			done := c.waitTask(task.TaskID, graph.SUCCEEDED)
			if done.Task.Output["Result"] != "A 已唤醒，B 已唤醒，后续节点已执行" {
				t.Fatal(done.Task.Output)
			}
		})
	}
}

// TestWakeDynamicKey 验证运行输入绑定与固定值相同的键时，一次回调会唤醒两条分支。
func TestWakeDynamicKey(t *testing.T) {
	c := newClient(t, startTestRuntime(t), "/api")
	body := `{
		"Engine":"durable", "Policy":{"ExecutionMode":"parallel"}, "Input":{"Event":"ready:42"},
		"Graph":{
			"InputSchema":{"type":"object","properties":{"Event":{"type":"string"}},"required":["Event"],"additionalProperties":false},
			"Nodes":[
				{"ID":"start","Kind":"__INNER__.start"},
				{"ID":"a","Kind":"manual_wait","Inputs":{"WaitKey":{"From":"$input","Field":"Event"}}},
				{"ID":"b","Kind":"manual_wait","Inputs":{"WaitKey":{"Value":"ready:42"}}},
				{"ID":"endA","Kind":"__INNER__.end"},
				{"ID":"endB","Kind":"__INNER__.end"}
			],
			"Edges":[
				{"ID":"aIn","From":"start.Out","To":"a.In"},
				{"ID":"bIn","From":"start.Out","To":"b.In"},
				{"ID":"aOut","From":"a.Out","To":"endA.In"},
				{"ID":"bOut","From":"b.Out","To":"endB.In"}
			]
		}
	}`
	var task engine.Receipt
	c.call(http.MethodPost, "/tasks", body, http.StatusAccepted, &task)
	c.waitTask(task.TaskID, graph.WAITING)
	c.call(http.MethodPost, "/tasks/"+task.TaskID+"/wake", `{"WaitKey":"ready:42"}`, http.StatusAccepted, nil)
	c.waitTask(task.TaskID, graph.SUCCEEDED)
}
