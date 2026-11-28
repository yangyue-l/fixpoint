# HTTP API 参考

服务默认监听 `:8787`（`HTTP_ADDR`）。所有业务接口在 `/api/v1` 下，需要 API Key。

- 认证：`Authorization: Bearer <key>` 或 `X-API-Key: <key>`，两种都支持
- 限流：按调用方分两个桶（通用请求 / 提交任务），超限返回 `429` + `Retry-After`
- 并发：按调用方限制「同时在跑的任务数」，超限也返回 `429`（响应体不同，见下）

免鉴权的两个端点：`/healthz`（探针拿不到密钥）与 `/metrics`（Prometheus 抓取端同理）。

---

## 端点总览

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/v1/tasks` | 提交修复任务，返回 202 |
| `GET` | `/api/v1/tasks` | 任务列表（最近 50 条） |
| `GET` | `/api/v1/tasks/:id` | 任务详情 |
| `GET` | `/api/v1/tasks/:id/steps` | 执行步骤（审计用） |
| `GET` | `/api/v1/tasks/:id/events` | SSE 实时事件流 |
| `POST` | `/api/v1/tasks/:id/cancel` | 取消任务 |
| `POST` | `/api/v1/verify` | 只跑 build/vet/test，同样投递队列 |
| `DELETE` | `/api/v1/cases/:id` | 下架一条历史案例 |
| `GET` | `/api/v1/stats` | 成功率 / 平均轮数 / 平均耗时 / 平均 token / 总成本 / 在跑数 |
| `GET` | `/healthz` | 健康检查 + 运行模式（免鉴权） |
| `GET` | `/metrics` | Prometheus 指标（免鉴权） |

---

## 提交修复任务

```http
POST /api/v1/tasks
Authorization: Bearer <key>
Content-Type: application/json

{
  "repo": "D:/code/myproject",
  "problem": "TestDiscountBoundary 失败：满 200 没有减 30",
  "max_iterations": 40,
  "allow_test_edit": false
}
```

| 字段 | 必填 | 说明 |
|---|---|---|
| `repo` | 是 | 目标仓库绝对路径，必须是 git 仓库 |
| `problem` | 是 | 问题描述：报错日志、失败的测试名、issue 正文都行 |
| `max_iterations` | 否 | ReAct 轮数上限，默认取 `AGENT_MAX_ITERATIONS`（40） |
| `allow_test_edit` | 否 | 允许改测试文件，默认 `false`（开了会让验证失去意义） |

响应 `202 Accepted`：

```json
{
  "id": "0ca837c1-d6b1-4cd5-ad17-1276b454f5b9",
  "kind": "fix",
  "status": "pending",
  "events": "/api/v1/tasks/0ca837c1-.../events"
}
```

同时回写两个头：`X-Request-ID`（本次请求的标识）和 `traceparent`（W3C 链路标识）。
把它们留着，出问题时能在日志里按 `trace_id` 找到整条链路。

**为什么是 202 而不是同步返回结果**：一次修复动辄几十秒到几分钟，同步等会把网关和客户端一起拖死。执行交给 worker，进度走 SSE。

---

## 订阅执行过程（SSE）

```http
GET /api/v1/tasks/:id/events
Authorization: Bearer <key>
Accept: text/event-stream
```

事件名即事件类型：

| event | 何时出现 | data |
|---|---|---|
| `history` | 连接建立时回放已落库的步骤 | `{"seq":0,"kind":"hint","content":"..."}` |
| `think` | 模型输出一段思考 | `{"seq":3,"kind":"think","content":"..."}` |
| `tool_call` | 调用了工具 | `{"seq":4,"kind":"tool_call","tool":"read_file","content":"{...}"}` |
| `tool_result` | 工具返回 | `{"seq":5,"kind":"tool_result","tool":"read_file","content":"..."}` |
| `hint` | 召回到历史案例（`seq=0`） | `{"seq":0,"kind":"hint","content":"召回 2 条…"}` |
| `error` | 任务失败 | `{"kind":"error","content":"失败原因"}` |
| `done` | 任务结束，客户端据此关闭连接 | `{"kind":"done","content":"done"}` |

注意：

- `history` 与实时事件可能**重复**（先订阅再回放的固有代价），客户端按 `seq` 去重。
- 消息重投时 `seq` 会重复，同样靠客户端去重。
- `done` 只发一次；即使 Pub/Sub 丢了结束信号，服务端也会靠定时回查状态（默认 10s）补发。
- 客户端连任意实例都能收到事件——事件总线走 Redis Pub/Sub，不依赖任务跑在哪个实例上。

```bash
curl -N -H "Authorization: Bearer $KEY" \
  http://127.0.0.1:8787/api/v1/tasks/$ID/events
```

---

## 查询任务

```http
GET /api/v1/tasks/:id
```

```json
{
  "id": "0ca837c1-...",
  "repo_path": "D:/code/myproject",
  "problem": "TestDiscountBoundary 失败",
  "kind": "fix",
  "status": "succeeded",
  "stage": "done",
  "ok": true,
  "steps": 6,
  "elapsed_ms": 21386,
  "model": "deepseek-v4.1-flash",
  "summary": "把两个严格大于改成大于等于",
  "diff": "-case total > 200:\n+case total >= 200:",
  "error": "",
  "caller": "demo",
  "tests_run": 7,
  "changed_files": 1,
  "changed_lines": 2,
  "prompt_tokens": 11400,
  "completion_tokens": 1500,
  "total_tokens": 12900,
  "cost_micros": 34800,
  "cost_yuan": 0.0348,
  "created_at": "2026-11-27T14:13:38.963+08:00",
  "updated_at": "2026-11-27T14:14:00.374+08:00"
}
```

状态机：

```
pending ──► running ──► succeeded
                │    └─► failed
                └──────► canceled
```

`stage` 说明这次卡在哪一步：

| 值 | 含义 |
|---|---|
| `build` / `vet` / `test` | 真正没通过，`error` 里是压缩后的报错 |
| `done` | 全部通过 |
| `notests` | 测试全过，但仓库一条用例都没有；开了 `require_tests` 时判未通过 |
| `scope` | 测试全过，但补丁超过文件数/行数上限，视为定位不准 |
| `budget` | token 预算用尽，任务没跑完 |

`ok` 来自 `go build → vet → test` 的真实结果，**不是**模型的自我汇报。
`tests_run` 是实际跑过的测试函数数——它是「这次通过有多硬」的唯一证据：`0` 表示
仓库没有测试，即便 `ok=true` 也只是编译级通过。按**测试函数**统计，
表驱动的多个 case 只算一条（`t.Run` 子测试不重复计数）。
`changed_files` 不含二进制产物（`go build` 留下的可执行文件属于验证副产品，
既不会进 diff，也不该算作业务改动）。
成本给两份：`cost_micros` 是**微元**整数（1 元 = 1000000），用来做 `SUM`/`AVG`
——金额用浮点累加几万次会飘，而这是事故级的飘；`cost_yuan` 是同一笔钱的元表示，
给人和前端直接显示。没配单价时两者都是 `0`，表示只记量不计价，**不是免费**。

---

## 取消任务

```http
POST /api/v1/tasks/:id/cancel
```

| 情况 | 返回 |
|---|---|
| 排队中或正在跑 | `200 {"id":"...","status":"canceled"}` |
| 已经取消过 | `200`（幂等，不报错） |
| 已 succeeded / failed | `409 {"error":"任务已结束，无法取消","status":"succeeded"}` |
| 不存在 | `404` |

取消做两件事：改库（拦住还在排队的任务）+ 发跨实例信号（叫停正在跑的实例）。
**取消不记成失败**——它不会污染成功率统计。

---

## 只验证

```http
POST /api/v1/verify
{"repo": "D:/code/myproject"}
```

返回和提交任务一样的 `202`（`kind: "verify"`），结果同样落库、可查、可推 SSE。
不建 worktree、不改任何文件，因此也不抢仓库锁。

> 早期版本是同步返回验证结果的。改成任务是因为一次 `go build + vet + test`
> 最长 300 秒，全压在接请求的进程上——纯 API 实例根本不该有执行能力。

---

## 下架案例

```http
DELETE /api/v1/cases/:id
```

案例 ID 就是当初那条任务的 ID，不用另找。

| 情况 | 返回 |
|---|---|
| 删除成功 | `200 {"id":"...","deleted":1}` |
| 不存在或已下架 | `404` |
| 未配置 Milvus | `409 {"error":"案例库未启用（未配置 MILVUS_ADDR）"}` |

案例会被当成「下次遇到类似问题的参考答案」塞进 prompt。修错了的案例必须能撤，
否则它会持续污染后续所有相似任务。

---

## 统计

```http
GET /api/v1/stats
```

```json
{
  "total": 12,
  "succeeded": 11,
  "failed": 1,
  "success_rate": 0.9166666666666666,
  "avg_steps": 6.1,
  "avg_elapsed_ms": 21546,
  "avg_tokens": 12900,
  "total_cost_micros": 417600,
  "total_cost_yuan": 0.4176,
  "inflight": 1
}
```

`total` 只统计**已结束**的任务；`inflight` 是 `pending + running`，两者口径不同。

`avg_tokens` / `total_cost_yuan` 是成本口径：只看成功率会被「便宜但经常失败」的
配置骗过去，两个数字必须一起看。`total_cost_micros` 是同额度的微元整数，
给需要继续聚合的调用方用。

---

## 错误响应

| 状态码 | 场景 | 关键头 / 字段 |
|---|---|---|
| `400` | 请求体缺字段或 JSON 非法 | `error` |
| `401` | 没带密钥 / 密钥不对 | `WWW-Authenticate: Bearer realm="codebug"` |
| `404` | 任务或案例不存在 | `error` |
| `409` | 状态冲突（取消已结束的任务、案例库未启用） | `error` + 当前状态 |
| `429` | 超出令牌桶配额 | `Retry-After: <秒>`、`retry_after_ms` |
| `429` | 在跑任务数达上限 | `inflight` / `max`，`error` 文案与限流不同 |
| `503` | 任务投递失败（broker 不可用） | 任务已落成 `failed`，不会挂在 pending |

两种 `429` 的区分方式：看响应体有没有 `inflight` 字段——有就是并发上限，没有就是限流。

---

## 健康检查

```http
GET /healthz
```

```json
{
  "status": "ok",
  "model": "deepseek-v4.1-flash",
  "instance": "api1",
  "bus": "redis",
  "lock": "redis",
  "queue": "rabbitmq",
  "ratelimit": "redis",
  "cancel": "redis",
  "auth": true,
  "cases": "milvus+async",
  "worker": false,
  "max_inflight": 1
}
```

每个字段都是「实际生效的实现」，不是配置值。看到 `local` 就说明那一项退化成
进程内实现了（多实例部署下必然出问题），比翻启动日志快得多。
