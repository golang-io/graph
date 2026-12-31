# 写入示例图

把内置示例图（`example/*.json`）保存到定义库。每张示例图写入前会删除同一 GraphID 的所有历史版本，仅用于演示环境。

- 路径：`/graphs/examples`
- Method：`POST`

## 请求

无请求体。

## 响应

`200 OK`：`{"Data": string[]}`，`Data` 为示例图的 `GraphID`。

## 错误码

| HTTP | Code | 场景 |
| --- | --- | --- |
| 400 | `Invalid` | 示例图未通过当前节点注册表的校验，例如 `demo_all_nodes` 需要显式注册 `http` 与 `llm`。 |
| 500 | `Internal` | 读取内置示例或写入失败 |

## 示例

```bash
curl -s -X POST http://127.0.0.1:8080/api/graphs/examples
```

```json
{
  "Data": [
    "demo_all_nodes", "demo_child_echo", "demo_code", "demo_implicit_fork",
    "demo_loop_merge", "demo_map_reduce", "demo_p1_control", "demo_perf_1000", "demo_tour", "demo_wait_wake"
  ]
}
```
