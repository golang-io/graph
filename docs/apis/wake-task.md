# 唤醒等待中的节点

`POST /tasks/{id}/wake`（演示服务前缀 `/api`），`id` 为 `TaskID`。
仅唤醒默认内置的 `manual_wait` 节点，无需额外注册 `builtin.ManualWaitNode{}`。此操作不是业务授权，也不会解除调试暂停。

## 请求

`Content-Type: application/json`。以下两种定位方式二选一：

- `{"WaitKey":"ready:A"}`：唤醒本 Task 内所有已在等待此键的手动等待节点。键精确匹配，不能有首尾空白，`manual:` 前缀保留给内部访问键。
- `{"RunID":"0196d116-4f83-7000-8000-000000000002","Seq":2}`：只唤醒一个分支的本次访问。控制台采用此方式，即使配置了相同的键也不会放行其他分支。

`WaitKey` 可在节点属性中填写固定字符串，或在「输入」中添加名为 `WaitKey` 的上游引用（引用优先）。留空时仅支持第二种方式。
从 `GET /tasks/{id}` 的 `Runs` 中查找 `Status=WAITING`、`WaitReason=external` 的目标分支，读取 `RunID` 和 `Seq`。
不同轮次需独立回调时，使用不同的业务键，防止迟到的旧回调命中新一轮等待。

## 示例

启动 `demo_wait_wake`，等两个节点进入外部等待后，分别发送：

```bash
curl -X POST "http://127.0.0.1:8080/api/tasks/$TaskID/wake" \
  -H 'Content-Type: application/json' -d '{"WaitKey":"ready:A"}'
curl -X POST "http://127.0.0.1:8080/api/tasks/$TaskID/wake" \
  -H 'Content-Type: application/json' -d '{"WaitKey":"ready:B"}'
```

## 响应与错误

`202 Accepted` 返回调度回执，不表示后续节点已完成。已结束的任务返回当前终态。最终输出见 [任务快照](describe-task.md) 或 [实时推送](watch-task.md)。

```json
{"TaskID":"0196d116-4f83-7000-8000-000000000001","EngineKind":"durable","Status":"RUNNING","Version":6,"GraphVersion":1}
```

错误示例：`{"Code":"Conflict","Error":"graph runtime: conflict: no matching node waiting for manual wake"}`。
`400 Invalid` 表示请求格式或参数错误，`400 Unsupported` 表示引擎不支持操作，`404 NotFound` 表示任务不存在，
`409 Conflict` 表示未命中当前等待（包括尚未登记、已推进、非手动节点）。`500 Corrupt` / `Internal` 表示存储损坏或内部错误。

## Go 业务节点

业务节点每次执行都要读取已提交的业务状态。条件未满足时返回 `node.WaitFor(key)`，可传多个键，任一键命中即重新执行当前节点。
使用 `node.WaitUntil(deadline, key)` 可在到期时复查；到期不代表成功，复查后不能重复登记已触发的截止时间。
外部回调应先完成身份和业务校验、提交状态，再调用 `rt.Wake(ctx, taskID, key)`。此调用会通知同一任务内所有匹配的活动节点，不需要运行时分支 ID。
若事件源有递增的正整数版本，可传 `rt.Wake(ctx, taskID, key, version)`，同一次访问忽略该键的重复或旧版本。普通通知可能触发多次复查，检查逻辑须可重复执行。

等待本身不轮询业务系统。`durable` 保存订阅与到期时间，重启后可继续；`immediate` 的运行状态仅在当前进程内有效。
