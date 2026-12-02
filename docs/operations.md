# 运维手册

面向「已经跑起来、现在要维护它」的场景。部署与配置见 [README](../README.md)，
接口细节见 [api.md](api.md)。

---

## 一、拓扑

### 单机全功能（开发 / 演示）

```
server.exe（WORKER=true）
  ├─ gin HTTP :8787
  └─ 队列消费者（prefetch = MAX_WORKERS）
```

一个进程既接 HTTP 又跑 agent。`/healthz` 里 `worker=true`。

### API 与 Worker 拆分（生产推荐）

```
server.exe × N（WORKER=false，无状态）      worker.exe × M（纯执行，带 WORKER_METRICS_ADDR）
        │                                            │
        └────────── RabbitMQ / Redis / MySQL / Milvus ┘
```

- API 层只做鉴权、限流、落库、投递、推 SSE，**一行执行代码都没有**
- worker 按 CPU 横向扩，`prefetch = MAX_WORKERS` 控制单机并发
- 两者通过 Redis Pub/Sub 交换事件，所以用户连任意 API 实例都能看到任意任务

### 启动顺序

| 顺序 | 组件 | 缺失后果 |
|---|---|---|
| 1 | MySQL | 配了 `MYSQL_DSN` 连不上 → **启动失败**（正确行为：状态不能丢） |
| 2 | Redis | 配了 `REDIS_ADDR` 连不上 → **启动失败**（事件、锁、限流、取消都靠它） |
| 3 | RabbitMQ | 配了 `RABBITMQ_URL` 连不上 → **启动失败**（任务不能丢） |
| 4 | Milvus | 连不上 → 只关掉案例召回，**照常服务** |
| 5 | Ollama | 没起 → 案例召回关闭，**照常服务** |

前三个是「正确性依赖」，后两个是「增强」。这个区分是刻意的：宁可起不来，
也不要带着「悄悄退化成单机版」的状态对外服务。

> Windows 上 Ollama 不在 compose 里（避免重复下载 1.2GB 模型），重启机器后要
> 手动 `ollama serve`。没起的时候 `/healthz` 的 `cases` 会变成 `off`。

---

## 二、监控

### 指标

API 实例（`:8787/metrics`）与 worker（`WORKER_METRICS_ADDR`，如 `:19091`）各暴露一份。**别用 9091**：compose 里 Milvus 已经占了它（见 `docker-compose.yml`），worker 会 bind 失败。

| 指标 | 类型 | 含义 |
|---|---|---|
| `fixpoint_http_requests_total{method,route,code}` | counter | 请求数，`route` 是路由模板不是真实路径 |
| `fixpoint_http_request_duration_seconds_sum/_count{method,route}` | summary | 请求耗时，自己算平均 |
| `fixpoint_worker_tasks_total{status}` | counter | 本 worker 处理完的任务数 |
| `fixpoint_worker_tasks_active` | gauge | 本 worker 正在处理的任务数 |
| `fixpoint_tasks_total{status}` | counter | 全库已结束任务数（抓取时查库） |
| `fixpoint_tasks_inflight` | gauge | 全库在跑任务数（pending + running） |
| `fixpoint_instance_info{instance,model,worker,bus,lock,queue,cancel,cases}` | gauge | 恒为 1，用来区分实例与「实际生效的实现」 |

### 建议告警

| 条件 | 为什么 |
|---|---|
| `rate(fixpoint_http_requests_total{code="401"}[5m]) > 1` | 有人在试密钥，或客户端配错了 |
| `rate(fixpoint_http_requests_total{code="429"}[5m]) > 5` | 配额不够，或某个调用方在刷 |
| `fixpoint_tasks_inflight` 持续 > 0 且 `worker_tasks_active` = 0 | 任务在排队但没有 worker 在跑：worker 挂了或队列积压 |
| `fixpoint_worker_tasks_total{status="failed"}` 快速增长 | 模型或仓库环境出问题了 |
| `fixpoint_instance_info{bus="local"}` | 某实例没连上 Redis，多实例下会出诡异问题 |
| 抓取 `/metrics` 超时 | 数据库慢了（指标里有两条 COUNT 查询） |

### 日志

默认 JSON（`LOG_FORMAT=text` 换人读的），写 stderr，由采集端收走。

公共字段：`time` `level` `msg`，有链路时还有 `trace_id` `span_id` `request_id`。

| `msg` | 何时 | 关键字段 |
|---|---|---|
| `http` | 每个业务请求 | `method` `route` `status` `duration_ms` `caller` `ip` |
| `task.done` | 任务结束 | `task_id` `status` `stage` `steps` `duration_ms` |
| `task.failed` | 任务失败 | `task_id` `reason` |
| `task.canceled` | 任务被取消 | `task_id` |
| `span.end` | 一次执行结束 | `span` `trace_id` `parent_span_id` `duration_ms` + 业务字段 |

常用查询（Loki / SLS 语法大同小异）：

```logql
# 一次请求触发的全部日志（跨 API 与 worker）
{app="fixpoint"} | json | trace_id="4bf92f3577b34da6a3ce929d0e0e4736"

# 某个任务的全过程
{app="fixpoint"} | json | task_id="0ca837c1-..."

# 慢请求
{app="fixpoint"} | json | msg="http" | duration_ms > 1000
```

---

## 三、排障

### 任务卡在 `pending`

1. `GET /healthz` 看 `queue` 是不是 `rabbitmq`（`local` 说明没配 `RABBITMQ_URL`，任务只在进程内存里）
2. 有没有 worker 在消费：worker 日志应有「开始消费任务队列」
3. RabbitMQ 管理台（`:15672`）看 `fixpoint.tasks` 的 Ready 数。有 Ready 但没消费者 → worker 挂了
4. 队列堆积但 worker 活着 → `prefetch`（`MAX_WORKERS`）太小，或所有 worker 都在等仓库锁
5. 提交接口返回 503、任务被置 `failed`（`error` 写着「任务投递失败」）→ 投递这一步就不通了。
   投递会等 broker 确认，所以拿到 503 意味着这条消息**确实没落盘**，不是「发出去了但没人接」。
   发布通道会自己重建一次；日志里出现「发布连接断开（…），下次投递时重建」说明已经自愈，
   连续 503 才需要查 RabbitMQ 本身

### 任务卡在 `running`

任务状态在抢锁**之前**就置成 running 了，所以「running 但很久没动静」有两种可能：

1. **在排队等仓库锁**：日志里会有「仓库 X 有任务在跑，本次排队 …」。等锁上限是 `REPO_LOCK_WAIT_SEC`
2. **真的卡住**：看 `GET /tasks/:id/steps` 最后一步是什么。卡在 `run_cmd` 通常是某个命令不返回（有超时兜底，会连测试子进程一起杀）
3. **终态没写进去**：任务其实已经跑完，但更新数据库失败。日志里会有「写入任务 … 终态失败」，
   消息会被转入死信队列；任务状态可能停在 running，需要人工核对后修正。正常情况下
   `persistTerminal` 已经重试过一次，连续失败说明数据库真的不可用

三种情况都能用 `POST /tasks/:id/cancel` 收场（终态没写进去的那条需要人工修正库里的状态）。

### SSE 连上了但收不到事件

1. 确认任务不是已经终态——终态任务只回放落库步骤，然后立刻 `done`
2. `/healthz` 的 `bus` 是 `local`？那跨实例必然收不到（任务在别的进程上）
3. 事件总量少是正常的：`think` / `tool_call` / `tool_result` 各一轮才几条
4. 兜底是定时回查（`SSE_POLL_SEC`，默认 10s）：极端情况下最多晚一个周期收尾
5. 回放与实时事件可能重复：落库事件带 SSE `id:`（`task_step.id`），按它去重即可；
   `seq` 只是轮次，同一轮可能有多条事件共享，不能当唯一标识

### 一直 401

- 密钥从 `API_KEYS` 解析，格式 `name:secret[:rpm[:task_rpm]]`。密钥里不能有冒号或逗号
- 启动日志会打印「N 个调用方 / M 把密钥」。M 比 N 大是正常的（轮换过渡期同名两把）
- 看日志里 401 那条的 `caller=-`：说明请求根本没通过鉴权

### 一直 429

两种，看响应体：

- 有 `inflight` / `max` → 并发上限，等任务跑完或调大 `MAX_INFLIGHT_PER_CALLER`
- 只有 `retry_after_ms` → 令牌桶限流，等 `Retry-After` 秒或调大 `RPM`

限流桶按**调用方名字**分，不按密钥分——换密钥不会重置配额。

### 案例召回不生效

1. `/healthz` 的 `cases` 必须是 `milvus` 或 `milvus+async`（`off` 表示没启用）
2. `MILVUS_ADDR` 配了但连不上 → 启动日志有「连接 Milvus 失败，历史案例召回关闭」
3. Ollama 没起 → 日志有「初始化向量模型失败」。`ollama list` 确认 `bge-m3` 在
4. 库是空的：只存**修复成功**的案例，前几次任务失败就不会有
5. 分数不够：`CASE_MIN_SCORE` 默认按 embedder 推荐值（bge-m3 是 0.62）。可以临时调到 0.5 观察

### 任务失败，但 stage 不是 build / vet / test

这三种不是「代码有问题」，是「结果不可信」，看 `error` 里的原话：

| stage | 含义 | 怎么办 |
|---|---|---|
| `notests` | 仓库一条测试用例都没有，`require_tests` 开着 | 给仓库补测试，或把 `require_tests` 关掉（此时「通过」只是编译级） |
| `scope` | 补丁超过 `max_changed_files` / `max_changed_lines` | 多半是没定位到病根；先确认测试真的能暴露问题，再考虑放宽上限 |
| `budget` | `token_budget` 用尽，任务被主动收尾 | 调大预算，或缩小问题描述——一次塞三个 bug 进去必然超 |

任务详情里的 `tests_run` 是最该先看的数字：它是 `0` 时，`ok=true` 也只代表编译通过。

### 成本和预期差太多

1. 详情里的 `prompt_tokens` 通常是大头：历史案例注入和失败摘要回填都会推高它
2. `price_*_per_m` 没配时为 0，成本列会一直显示 0——这不是省钱，是没计价
3. `avg_tokens` 突然翻倍，先看 `steps`：轮数涨了通常是模型在原地打转（同一个编译错误反复试）
4. 详情里 token / 成本全是 0，且日志有「网关未返回 usage」→ 网关没报用量，报告里 `usage_known=false`。
   这不是免费，配置的 `token_budget` 也因此不会触发；轮数上限仍然生效

### 仓库里出现奇怪的东西

- `git worktree list` 里有不存在的目录 → 进程被 kill 留下的，或者失败任务保留的现场。
  worker 每小时自动 `Sweep` 一次（只清年龄 > 1 小时的），实例启动时也会扫一次；
  也可以手工 `git worktree prune`
- `%TEMP%\fixpoint-wt-*` 越来越多 → 这些是失败任务的现场（保留给续跑）。正常会在
  1 小时后被自动清掉；如果一直不清，先确认 worker 在跑（纯 API 实例不做定期清理）
- 主工作区被改动过 → 不该发生。所有改动都在 `%TEMP%\fixpoint-wt-*` 里

---

## 四、日常操作

### 密钥轮换（不停机）

```bash
# 1. 同时挂新旧两把（配额必须一致，否则启动报错）
API_KEYS=demo:新密钥:600:10,demo:旧密钥:600:10

# 2. 重启，确认启动日志是「1 个调用方 / 2 把密钥」

# 3. 客户端全部切到新密钥后，删掉旧的那条再重启
API_KEYS=demo:新密钥:600:10
```

两把密钥共用同一份额度（按调用方名字分桶），所以轮换期间不会出现「配额翻倍」。
目前每步仍需重启（没有热加载）。

### 下架一条错误案例

```bash
curl -X DELETE -H "Authorization: Bearer $KEY" \
  http://127.0.0.1:8787/api/v1/cases/<task-id>
```

案例 ID 就是任务 ID。删完之后那条不会再被召回。

### 交付一个补丁

```bash
# 下载：直接得到一个标准 patch 文件
curl -s -H "Authorization: Bearer $KEY" \
  http://127.0.0.1:8787/api/v1/tasks/<task-id>/patch -o fix.patch

# 或者让服务自己打回原仓库（只改工作区，不提交）
curl -X POST -H "Authorization: Bearer $KEY" \
  http://127.0.0.1:8787/api/v1/tasks/<task-id>/apply
```

应用前会比对当前 HEAD 与补丁基线，不一致返回 409 并给出 `expected` / `actual`——
这时候别硬来，重新提交一次修复。apply 只改工作区：落到哪条分支、要不要提交，由人决定；
同仓库有任务在跑时会返回 503（拿不到仓库锁），等它跑完再试。

### 续跑一个失败任务

```bash
curl -X POST -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"hint":"折扣逻辑在 discount.go，注意边界值"}' \
  http://127.0.0.1:8787/api/v1/tasks/<task-id>/retry
```

失败的工作区会保留 1 小时，续跑在同一个副本里接着改；现场已被清理就退化成从头重跑，
任务详情里的 `resumed` 会记成 `false`。只有 `failed` 的任务能续跑，同一条链上还有
任务在跑时返回 409（`active` 是链上在跑的条数）。

### 案例清理（保留期 + 条数上限）

两个维度，都跑在 **worker** 的消费循环里，每 6 小时一次——纯 API 实例不清理，
全部停着的时候也不清理。任一失败都不影响另一个。

| 配置 | 默认 | 清什么 |
|---|---|---|
| `CASE_RETENTION_DAYS` | `90` | 太老的（`0` = 不限） |
| `CASE_MAX_COUNT` | `5000` | 太多的（按最旧优先删，`0` = 不限） |

只配保留期是不够的：一个每天跑几十次的实例，90 天内能堆到几万条，一条都没过期，
而召回是 topK 取最近的几条——池子变大不会让命中更准，只会更慢、噪声更多。
被删的条数会打进日志（`已清理 N 条最旧的案例`），方便确认它真的在工作。

### 数据库迁移

Docker 只在**首次建库**时执行 `migrations/`，之后的迁移要按编号顺序手动应用：

```powershell
Get-Content migrations/005_task_base_commit.sql -Raw |
  docker exec -i fixpoint-mysql mysql -uroot -p<pwd> codebug
Get-Content migrations/006_task_retry.sql -Raw |
  docker exec -i fixpoint-mysql mysql -uroot -p<pwd> codebug
Get-Content migrations/007_task_resumed.sql -Raw |
  docker exec -i fixpoint-mysql mysql -uroot -p<pwd> codebug
```

`005` 到 `007` 对已有库都是**必须执行**的：这些列都在 gorm 的写入字段里，
缺列不会静默忽略，而是让整条任务落库失败——`base_commit`、`resumed` 影响终态更新，
`retry_of` 影响创建。

### 备份

有状态的只有 MySQL（任务与步骤）。Redis 里全是可重建的临时状态（锁、令牌桶、
取消标记、Pub/Sub），Milvus 里是可以重新积累的案例库。

```powershell
docker exec fixpoint-mysql mysqldump -uroot -p<pwd> codebug > backup.sql
```

---

## 五、容量与调参

| 旋钮 | 默认 | 调大的代价 |
|---|---|---|
| `MAX_WORKERS`（= prefetch） | 2 | 每个任务都要编译整个仓库，CPU 是硬上限 |
| `AGENT_MAX_ITERATIONS` | 40 | 修不好时更烧 token |
| `REPO_LOCK_TTL_SEC` | 90 | 进程被 kill 后，同一仓库要等这么久才能再开工 |
| `REPO_LOCK_WAIT_SEC` | 180 | 排队更久才判失败 |
| `CASE_TOP_K` | 3 | 塞进 prompt 的案例变多，挤占上下文 |
| `MAX_INFLIGHT_PER_CALLER` | 5 | 单个调用方能把队列占满 |

经验值：一台 8 核机器跑 2 个 worker（`MAX_WORKERS=2`）比较稳，编译会和模型调用抢 CPU。

越界值（0 或负数）在加载时回落到默认值：`SSE_POLL_SEC=0` 会让 `time.NewTicker` panic，
`REPO_LOCK_TTL_SEC=0` 会让所有任务拿不到锁，`VERIFY_TIMEOUT_SEC=0` 会让验证立即超时。
只处理非法值，等待时间、预算、配额、保留期这些 `0` 本身有意义的项保持原样。
