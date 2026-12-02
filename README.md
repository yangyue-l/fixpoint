# fixpoint

> 自动改 bug 的 Go Agent：给它一个仓库和一段报错，它在隔离工作区里定位、改写、验证，**用 `go build → vet → test` 的真结果判定成败**，模型说了不算。

一个可以当成服务跑、也可以挂进 AI 编辑器的 Go Agent 内核。gin 服务端是主体，MCP Server 与 CLI 复用同一套内核。

> **文档**：[API 参考](docs/api.md) · [运维手册](docs/operations.md) · [开发指南](docs/development.md) · [结构说明](docs/structure.md)
>
> 本文是总览：为什么这么设计、架构长什么样、实测数据如何。细节在 `docs/` 里。

---

## 它解决什么问题

让 LLM 改代码，最难的不是「让它写」，而是三件事：

| 问题 | 这里的做法 |
|---|---|
| 改坏了怎么办 | 全程在 detached `git worktree` 里改，主工作区零污染，失败直接删目录 |
| 怎么知道真改对了 | `go build → vet → test` 全绿才算修好，模型自述一律不算数 |
| 怎么防止它「作弊」 | 工具层默认拒绝写 `*_test.go`；`run_cmd` 走白名单 + 拒绝 shell 元字符 |
| 一次跑一分钟，用户等不了 | 提交即返回 202，执行过程通过 SSE 实时推送 |
| 多实例部署时 SSE 收不到事件 | 事件总线走 Redis Pub/Sub，任务跑在 A 实例、SSE 连 B 实例也能看到 |
| 同一仓库被并发改写 | 仓库级 Redis 分布式锁串行化，带自动续约 |
| 进程重启把在跑的任务弄丢 | 任务派发走 RabbitMQ，未 ack 的消息重投给别的实例 |
| HTTP 层被重 CPU 的编译拖累 | 执行层拆成独立的 `cmd/worker`，按 CPU 单独扩容 |
| 接口裸奔、被刷爆 | API Key 鉴权（常量时间比较）+ 按调用方的令牌桶限流，提交任务单独一个更紧的桶 |
| 一个调用方把队列堆满 | 按调用方的并发任务上限：数的是「还没跑完的任务」，不是请求速率 |
| 同一个坑反复踩 | 修成功的案例存进 Milvus，下次开工前**用本地 bge-m3 做语义召回**，相似案例注入 prompt |
| 用户点了取消，任务还在烧 | 取消 = 改库 + 跨实例信号：排队中的拦下，正在跑的当场中止，且**不记成失败** |
| 一个只读的验证也能拖住整个 API | `/verify` 同样投递队列：API 实例零执行，结果落库、可取消、能推 SSE |
| 跨实例出问题只能靠时间戳猜 | 结构化日志 + W3C `traceparent` 跨进程传播：API、队列、worker 三段共用同一个 `trace_id` |
| 案例修错了会一直带偏模型 | `DELETE /api/v1/cases/:id` 下架；保留期清「太老的」、条数上限清「太多的」 |
| 光看「成功」不知道含金量 | 记录实际跑了几条断言、补丁多大：仓库没测试就标成**编译级通过**，大补丁判「定位不准」，都不冒充真验证 |
| 一次修复花多少钱说不清 | 每次任务记录 token 与成本；超预算就地收尾判未通过，不让它「修不动还硬修」 |
| 凭什么说它真的能修 bug | `cmd/eval` 跑一组带已知 bug 的用例，输出成功率、平均轮数、耗时与成本（当前 5/5、6 轮、约 50s） |





---

## 架构

```mermaid
flowchart TB
    subgraph clients["客户端"]
        C1["HTTP 调用方<br/>POST /api/v1/tasks"]
        C2["SSE 订阅者<br/>GET /api/v1/tasks/:id/events"]
        C3["Cursor / Claude Code<br/>MCP stdio"]
        C4["CLI: cr fix"]
    end

    subgraph apiA["API 实例 A · gin（WORKER=false，无状态）"]
        A0["auth → ratelimit<br/>中间件"] --> A1["createTask<br/>落库 + 投递<br/>202 Accepted"]
        A1 --> A2["queue.Publish"]
        A0 --> A3["streamEvents<br/>SSE"]
        A3 --> A4["broker.Subscribe"]
        A0 --> A5["cancelTask<br/>改库 + 取消信号"]
        A5 --> A6["cancel.Request"]
    end

    subgraph workerW["Worker 实例 W · 纯执行"]
        W1["queue.Consume<br/>prefetch=2"] --> W2["runner.Handle<br/>按 kind 分支"]
        W2 --> W7["cases.Recall<br/>历史相似案例"]
        W7 --> W3["仓库锁<br/>SET NX PX + 看门狗"]
        W3 --> W4["agent 内核<br/>eino ADK"]
        W4 --> W5["verify<br/>build → vet → test"]
        W4 --> W6["broker.Publish"]
        W2 --> W8["cases.Add<br/>只存成功的"]
        W2 -.kind=verify.-> W5
        W9["cancel.Watch"] -.收到信号即中止.-> W4
    end

    subgraph mw["中间件（Docker）+ 本地模型"]
        MQ["RabbitMQ<br/>quorum 队列 + 死信"]
        R["Redis 7<br/>Pub/Sub · 分布式锁 · 令牌桶 · 取消信号"]
        M["MySQL 8.4<br/>task / task_step"]
        V["Milvus 2.6<br/>案例向量库"]
        O["Ollama · bge-m3<br/>1024 维语义向量"]
    end

    subgraph iso["任务隔离"]
        WT["git worktree<br/>detached HEAD"]
    end

    C1 --> A0
    C2 --> A0
    C3 -.复用内核.-> W4
    C4 -.复用内核.-> W4
    A2 --> MQ
    MQ --> W1
    W6 --> R
    R --> A4
    A4 --> C2
    A1 --> M
    A3 --> M
    A5 --> M
    A6 --> R
    R --> W9
    W3 --> R
    W7 --> O
    W8 --> O
    W7 --> V
    W8 --> V
    W4 --> WT
    W4 --> W5
```

一次修复的时序：

```mermaid
sequenceDiagram
    autonumber
    participant U as 客户端
    participant S as API 实例 A
    participant Q as RabbitMQ
    participant W as Worker
    participant R as Redis
    participant G as Agent（eino ADK）
    participant V as verify

    U->>S: POST /api/v1/tasks {repo, problem}<br/>Authorization: Bearer ***
    S->>S: 鉴权（常量时间比较）→ 限流（提交桶）<br/>失败则 401 / 429，不消耗后端资源
    S->>S: 落库 status=pending
    S->>Q: Publish 任务消息（持久化）
    S-->>U: 202 {id, events 地址}
    Note over S,U: 提交到此结束，HTTP 层不再占用资源

    Q->>W: 投递（prefetch 内的并发）
    W->>R: SET NX PX 仓库锁
    Note over W: 抢不到锁就在 REPO_LOCK_WAIT_SEC 内排队

    loop ReAct，最多 40 轮
        G->>WT: list_dir / read_file / search
        G->>WT: edit_file（拒绝 *_test.go）
        G->>WT: run_cmd（白名单 + 无 shell 元字符）
        G->>W: OnEvent（think / tool_call / tool_result）
        W->>W: 落库 task_step，拿到 id
        W->>R: Publish 事件（带 task_step.id）
        R-->>U: SSE 实时推送（id 用于去重）
    end

    W->>V: go build → vet → test
    V-->>W: 全绿 / 失败输出（压缩后）
    W->>W: 落库 status=succeeded|failed + diff
    W->>R: Publish done
    W->>R: 释放仓库锁（Lua 比较删除）
    W->>Q: ACK

    Note over Q,W: Worker 中途被 kill → 消息未 ack，重投给另一个 Worker<br/>终态检查保证不会重复执行已完成的任务

    Note over U,W: POST /api/v1/tasks/:id/cancel → 库里置 canceled + Redis 取消信号<br/>正在跑的实例当场中止（不记成失败），排队中的任务被取到时直接跳过
```


---

## 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 语言 | Go 1.26.4 | |
| HTTP | gin v1.12.0 | 路由 + SSE 推流 |
| Agent | eino v0.9.23（ADK） | `adk.NewChatModelAgent`，ReAct 内建；**不用**已弃用的 `flow/agent/react` |
| 模型通道 | eino-ext openai v0.1.13 | OpenAI 兼容协议，可接 DeepSeek / 任意兼容端点 |
| ORM | gorm v1.31.2 + driver/mysql v1.6.0 | |
| 数据库 | MySQL 8.4 | Docker 起，`migrations/001_init.sql` 建表 |
| 缓存/协调 | go-redis v9.24.0 | Pub/Sub 事件总线 + `SET NX PX` 分布式锁 |
| 消息队列 | amqp091-go v1.17.0 | RabbitMQ quorum 队列 + 死信队列 + prefetch 控并发 |
| 向量库 | Milvus 2.6（REST） | 历史案例召回；**不引 gRPC SDK**，直接打 RESTful 接口 |
| 向量模型 | Ollama + bge-m3（本地） | 1024 维多语言向量；问题描述不出本机。没模型时退化为字符 n-gram 哈希 |
| MCP | modelcontextprotocol/go-sdk v1.8.0 | `fix_bug` / `verify_repo` 两个任务级工具 |
| 测试 | miniredis v2.41.0 | 内存 Redis 做单测，真中间件做集成测试 |
| 日志/追踪 | `log/slog` + 手写 traceparent | 标准库零依赖；W3C 格式，要接 Jaeger/Tempo 时换成 OTel SDK 即可 |
| CI | GitHub Actions | 只跑 `windows-latest`：gofmt → build → vet → test |


---

## 目录结构

```
cmd/
  server/           HTTP 服务入口（gin，可只接 HTTP 也可兼做 worker）
  worker/           纯执行层入口（只消费队列，不接 HTTP）
  cr/               CLI：cr fix / cr verify
  mcp/              MCP Server（stdio）
  eval/             评估：跑一组已知 bug，输出成功率/轮数/耗时/成本
internal/
  app/              组件装配（存储/Redis/队列/引擎/鉴权），供两个入口复用
  api/              gin 路由、SSE、任务投递、鉴权与限流中间件
  auth/             API Key 解析与常量时间比对
  ratelimit/        令牌桶限流（Redis Lua 共享 / 进程内降级）
  cases/            历史案例库：本地 bge-m3 向量 + Milvus REST + 哈希兜底
                    写入异步化（Async 装饰器，只把 Add 变成入队）
  runner/           执行层：召回案例 → 加锁 → 跑 agent → 写结果 → 存案例（Fixer 三入口共用）
  queue/            任务队列接口 + RabbitMQ 实现 + 进程内降级
  agent/            eino ADK 组装、system prompt、Fix 闭环、OnEvent 回调、结果可信度判定
  tools/            5 个工具 + 越界防护 + 命令白名单
  verify/           build → vet → test，统计实际跑了多少用例，失败输出压缩
  proc/             外部命令：取消时杀整棵进程树、有上限的输出缓冲
  textutil/         按字节截断但不切断 UTF-8 字符
  workspace/        worktree 生命周期、diff（过滤二进制）、改动规模统计
  store/            Store 接口 + gorm/MySQL + 内存双实现（含用量与成本列）
  broker/           事件总线接口 + Redis Pub/Sub + 进程内降级
  coord/            多实例协调：仓库级分布式锁 + 任务取消信号（都是 Redis + 进程内降级）
  obs/              可观测性三件套：slog 装配、W3C traceparent、指标注册表
  config/           配置加载：.env（密钥）+ 项目根 config/config.yaml（本地实配，不进仓库）
  mcpserver/        MCP 工具实现
eval/cases/         5 个用例：阈值边界 / 分页越界 / 空输入 / UTF-8 截断 / 错误包装
migrations/         建表脚本（001 建表 / 002 调用方 / 003 任务类型 / 004 验收强度与成本）
.github/workflows/  CI：windows-latest 上跑 gofmt → build → vet → test
docker-compose.yml  redis:7-alpine + mysql:8.4 + rabbitmq:4-management + milvus:2.6.5(+etcd+minio)
```

逐个文件的职责、依赖方向见 [docs/structure.md](docs/structure.md)；
任务/步骤/案例等数据结构的字段与状态机见 [docs/data-model.md](docs/data-model.md)。

`workspace/` 里除了 worktree 生命周期，还有 `Sweep`：进程被 kill 时 `Close`
根本没机会执行，留下的目录和 `.git/worktrees` 注册项会让下一次 `git worktree add`
失败，所以启动时按「目录年龄 > 1 小时」清一遍。


---

## 快速开始

```bash
# 1. 起中间件（MySQL 首启自动建表）
docker compose up -d
docker compose ps          # 六个都 healthy 再继续（redis/mysql/rabbitmq/milvus/etcd/minio）

# 2. 配置
cp .env.example .env                                                 # 密钥
cp config/config_example.yaml config/config.yaml   # 其余配置

# .env 只放密钥：
#   OPENAI_API_KEY   模型密钥（必填）
#   API_KEYS         调用方凭据 name:secret[:rpm[:task_rpm]]，逗号分隔
#   OPENAI_BASE_URL  OpenAI 兼容端点；用官方 DeepSeek 可留空
```

其余配置（端口、模型名、超时、阈值、限流、日志，以及带密码的连接串）都在
`config/config.yaml` 里。**这份文件含密码，已在 `.gitignore` 中**，
仓库里只有同目录的 `config_example.yaml` 模板。加载优先级是
「内置默认值 → `config/config.yaml` → 环境变量」，所以容器部署时用 `REDIS_ADDR=...`
覆盖即可，不必为环境差异重新打包。

> **端口被本机 MySQL / Redis 抢占时会「连到别处」**：Windows 上 `127.0.0.1` 比 `0.0.0.0`
> 更具体，而 Docker 发布在 `0.0.0.0:3306`、本机或 WSL 里的实例监听 `127.0.0.1:3306`，
> 客户端会优先命中后者，表现为「容器健康、密码也对，却 Access denied」。
> 这时不用改 compose，把 `config/config.yaml` 里的连接串换成 IPv6 回环即可：
> `tcp([::1]:3306)` 与 `redis_addr: "[::1]:6379"`。

向量模型跑在宿主机上，不在 compose 里（复用已拉好的模型，不必再下载 1.2GB）：

```bash
ollama serve &
ollama pull bge-m3          # 1.2GB，只需一次
curl -s localhost:11434/api/tags   # 确认模型在
```

没有 Ollama 就把 `config/config.yaml` 里的 `embedder` 改成 `hashing`——用字符 n-gram 兜底，
召回质量差一些（只能对字面重合敏感），但整条链路照样跑通。

# 3. 构建
go build -o bin/server.exe ./cmd/server
go build -o bin/worker.exe ./cmd/worker
go build -o bin/cr.exe     ./cmd/cr

# 4. 跑起来
./bin/server.exe                                  # :8787，默认同进程也消费队列
./bin/cr.exe fix -repo D:/tmp/fixture -problem "..."   # 或直接用 CLI
```

**不配中间件也能跑**：没有 `MYSQL_DSN` 用内存存储，没有 `REDIS_ADDR` 用进程内总线/锁/限流，
没有 `RABBITMQ_URL` 用进程内队列，没有 `API_KEYS` 就不鉴权，没有 `MILVUS_ADDR` 就关掉案例召回——
都能跑通，只是各自少一层保障。每种降级都会打日志，不会静默。


### 拆开 API 与 Worker

```bash
# 纯 API 实例：只接 HTTP，不跑 agent
HTTP_ADDR=:8787 INSTANCE_ID=A WORKER=false ./bin/server.exe

# 执行层：可以起多个，按 CPU 横向扩
INSTANCE_ID=W1 ./bin/worker.exe
INSTANCE_ID=W2 ./bin/worker.exe

curl localhost:8787/healthz
# {"bus":"redis","lock":"redis","queue":"rabbitmq","worker":false,...}
```

任务提交到哪个 API 实例、最终被哪个 worker 执行，由 RabbitMQ 决定；
SSE 靠 Redis Pub/Sub 跨进程送达，所以用户连任意 API 实例都能看到进度。
`/healthz` 直接暴露 `bus` / `lock` / `queue` 模式 —— 哪个实例漏配了中间件，一眼就能看出来。


---

## 配置项

配置分两处，界线是「要不要提交」：密钥进 `.env`，其余（含带密码的连接串）
进 `config/config.yaml`，而后者本身不进仓库。

### `.env` —— 只放密钥（已在 `.gitignore`）

| 变量 | 必填 | 说明 |
|---|---|---|
| `OPENAI_API_KEY` | ✅ | 模型密钥，缺了直接启动失败 |
| `OPENAI_BASE_URL` | | OpenAI 兼容端点；留空用配置文件里的 `base_url` |
| `API_KEYS` | | `name:secret[:rpm[:task_rpm]]`，逗号分隔；为空则不鉴权（启动告警）。**同名多条 = 轮换过渡期**（配额须一致） |

> 模型密钥与调用方密钥即使写进配置文件也不会被读取——它们根本不在配置结构里，
> 这一点有单元测试守着。连接串是例外：它可能带密码，靠 `.gitignore` 兜。

### `config/config.yaml` —— 本地实配（不进仓库）

模板是同目录的 `config_example.yaml`，`cp` 一份改改就能跑。

| 键 | 默认值 | 说明 |
|---|---|---|
| `http_addr` | `:8787` | 监听地址 |
| `worker` | `true` | 本实例是否消费队列；纯 API 实例设 `false` |
| `worker_metrics_addr` | 空 | worker 的只读指标端口（如 `:19091`，注意 9091 被 Milvus 占了） |
| `instance_id` | 随机 8 位 | 实例标识，排障用 |
| `base_url` | `https://api.deepseek.com/v1` | OpenAI 兼容端点 |
| `model` | `deepseek-chat` | 模型名 |
| `max_iterations` | `40` | ReAct 轮数上限，防死循环烧钱 |
| `llm_timeout_sec` | `180` | 单次模型调用超时 |
| `verify_timeout_sec` | `300` | 单次 go build / vet / test 超时 |
| `max_changed_files` | `10` | 补丁最多改几个文件，超了判「定位不准」（`0` 不限） |
| `max_changed_lines` | `400` | 补丁增删行数上限（`0` 不限） |
| `require_tests` | `false` | `true` 时仓库没有测试用例直接判未通过；默认 `false`，此时只是编译级通过 |
| `token_budget` | `0` | 单次任务 token 上限，超了就地收尾判未通过（`0` 不限） |
| `price_input_per_m` / `price_output_per_m` | `0` / `0` | 模型单价（元 / 百万 token），填了才折算成本；`0` 表示只记量 |
| `mysql_dsn` | 空 | 为空则用内存存储；必须带 `parseTime=true`，否则 DATETIME 扫不进 `time.Time` |
| `rabbitmq_url` | 空 | 为空则任务队列退化为进程内（重启丢在跑的任务） |
| `redis_addr` | 空 | 为空则总线、锁、限流全部退化为进程内 |
| `redis_db` / `redis_prefix` | `0` / `fixpoint` | 共用同一 Redis 时靠 prefix 隔离 |
| `redis_password` | 空 | Redis 密码 |
| `max_workers` | `2` | 同时跑几个 agent（每个都要编译，别调大） |
| `queue_name` | `fixpoint.tasks` | 主队列名；死信队列自动为 `<队列名>.dlq` |
| `repo_lock_ttl_sec` | `90` | 仓库锁过期时间，看门狗按 TTL/3 续约 |
| `repo_lock_wait_sec` | `180` | 抢不到锁时最多排队等多久 |
| `sse_poll_sec` | `10` | SSE 定时回查状态间隔（Pub/Sub 无历史，需要兜底） |
| `rate_limit_rpm` | `120` | 每个调用方每分钟的通用请求上限，`0` 不限 |
| `task_rate_limit_rpm` | `10` | 提交任务的每分钟上限，单独一个桶 |
| `max_inflight_per_caller` | `5` | 每个调用方同时在跑的任务上限（`0` 不限） |
| `milvus_addr` | 空 | 为空则关闭历史案例召回（不写也不读） |
| `case_collection` | `fixpoint_cases` | Milvus 集合名 |
| `case_top_k` | `3` | 每次召回几条案例 |
| `case_min_score` | `0` | 相似度阈值；`0` 表示用 embedder 的推荐值（bge-m3 为 0.62，哈希为 0.25） |
| `case_retention_days` | `90` | 案例保留天数，`0` 表示永不清理 |
| `case_max_count` | `5000` | 案例条数上限，超出后删最旧的，`0` 表示不限 |
| `embedder` | `hashing` | 向量实现：`ollama`（本地模型）或 `hashing`（字符 n-gram 兜底） |
| `ollama_url` / `embedding_model` | `http://127.0.0.1:11434` / `bge-m3` | 本地向量模型（维度启动时实测，不写死） |
| `embedding_dim` | `512` | 哈希向量维度（用真模型时不生效） |
| `log_level` / `log_format` | `info` / `json` | `json` 给采集端，`text` 本地人读 |

用别的配置文件：`CONFIG_FILE=/path/to/config.yaml`。
显式指定却找不到文件会**直接报错**，不会静默回落到默认值。

数值越界会在加载时回落到默认值：`sse_poll_sec: 0` 会让 `time.NewTicker` panic，
`repo_lock_ttl_sec: 0` 会让所有任务拿不到锁，`verify_timeout_sec: 0` 会让验证立即超时。
只处理非法值——等待时间、预算、配额、保留期这些 `0` 本身有意义的项保持原样。

不加参数时的查找顺序是「当前目录 → `internal/config/`」。任意配置项都能用
环境变量覆盖（`REDIS_ADDR`、`MAX_WORKERS`…），优先级最高。

---

## HTTP API

除 `/healthz` 外全部需要 API Key（`Authorization: Bearer <key>` 或 `X-API-Key: <key>`）。

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| `POST` | `/api/v1/tasks` | ✅ | 提交修复任务：落库 + 投递队列，返回 202 与 SSE 地址 |
| `GET` | `/api/v1/tasks` | ✅ | 任务列表（最近 50 条） |
| `GET` | `/api/v1/tasks/:id` | ✅ | 任务详情（含 diff、summary、耗时、`tests_run`、改动范围、token 与成本） |
| `GET` | `/api/v1/tasks/:id/steps` | ✅ | 执行步骤（审计用） |
| `GET` | `/api/v1/tasks/:id/events` | ✅ | **SSE 实时事件流** |
| `GET` | `/api/v1/tasks/:id/patch` | ✅ | 下载补丁（`text/x-patch`，带 `<id>.patch` 文件名）；未结束 409，无补丁 404 |
| `POST` | `/api/v1/tasks/:id/apply` | ✅ | 把补丁打回原仓库：四道闸门（已验证 / 有基线 / HEAD 一致 / 持仓库锁），只改工作区不提交 |
| `POST` | `/api/v1/tasks/:id/retry` | ✅ | 失败任务续跑：新建任务接管上次保留的工作区，可带 `hint` 补充说明 |
| `POST` | `/api/v1/tasks/:id/cancel` | ✅ | 取消任务：改库 + 跨实例信号；已结束返回 409，重复取消幂等 200 |
| `POST` | `/api/v1/verify` | ✅ | 只跑 build/vet/test，同样投递队列（202 + 任务 ID），不改任何文件 |
| `DELETE` | `/api/v1/cases/:id` | ✅ | 下架一条历史案例（ID 即任务 ID）；不存在回 404，案例库未启用回 409 |
| `GET` | `/api/v1/stats` | ✅ | 成功率 / 平均轮数 / 平均耗时 / 平均 token / 总成本 / 在跑任务数 |
| `GET` | `/healthz` | ❌ | 健康检查 + 运行模式（探针拿不到密钥） |
| `GET` | `/metrics` | ❌ | Prometheus 文本格式指标（HTTP 计数/耗时、任务统计、实例身份） |

```bash
KEY='sk-demo-change-me'

curl -X POST localhost:8787/api/v1/tasks \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{
  "repo": "D:/tmp-codebug-fixture",
  "problem": "满 200 应减 30、满 500 应减 80，但 200 和 500 没享受折扣"
}'
# {"events":"/api/v1/tasks/<id>/events","id":"<id>","kind":"fix","status":"pending"}

curl -N -H "Authorization: Bearer $KEY" localhost:8789/api/v1/tasks/<id>/events
# 换成另一个实例也照样能收到
```

SSE 事件类型：`history`（回放落库步骤）、`hint`（召回的历史案例数）、`think`、`tool_call`、`tool_result`、`error`、`done`。

落库事件带标准 SSE `id:` 字段（值就是 `task_step.id`），回放与实时事件重叠时客户端按它去重；`seq` 是「第几轮」，同一轮可能有多条事件共享，不能当唯一标识。服务端在单条连接内也会按 `id` 去重。

错误响应：

| 状态码 | 场景 | 关键头 / 字段 |
|---|---|---|
| `401` | 没带密钥 / 密钥不对 | `WWW-Authenticate: Bearer realm="fixpoint"` |
| `429` | 超出该调用方的令牌桶配额 | `Retry-After: <秒>`，响应体含 `retry_after_ms` |
| `429` | 该调用方在跑的任务已达并发上限 | 响应体含 `inflight` / `max`，与限流用 `error` 文案区分 |
| `503` | 任务投递失败（broker 不可用） | 任务已落成 `failed`，不会挂在 pending |


### 可观测性

日志是结构化的（默认 JSON，`LOG_FORMAT=text` 换成人读的），一条请求一行：

```json
{"time":"...","level":"INFO","msg":"http","method":"POST","route":"/api/v1/tasks","status":202,"duration_ms":33,"caller":"demo","ip":"127.0.0.1","trace_id":"4bf92f35...","span_id":"cb63dc3bb4beea7c","request_id":"04c0cfd3"}
```

`trace_id` / `span_id` / `request_id` 由日志 handler 从 context 自动补，业务代码只写 `slog.InfoContext`。`X-Request-ID` 与 `traceparent` 都会回写响应头，调用方拿着它们就能去日志里找整条链路。

CLI（`cr`）与 MCP 入口不装配这套：它们的日志是给人当场看的，保持文本格式更合适。

一次任务执行在 worker 侧还会多一行 span：

```json
{"level":"INFO","msg":"span.end","span":"task.fix","trace_id":"4bf92f35...","span_id":"4dd09f15...","parent_span_id":"0bc81ba4...","duration_ms":21386,"task_id":"f2e90542...","status":"succeeded"}
```

`GET /metrics` 是手写的 Prometheus 文本格式（不引 client_golang）：

```
fixpoint_http_requests_total{code="200",method="GET",route="/api/v1/tasks"} 12
fixpoint_http_requests_total{code="401",method="GET",route="/api/v1/tasks"} 3
fixpoint_http_request_duration_seconds_count{method="GET",route="/api/v1/tasks"} 15
fixpoint_worker_tasks_total{status="succeeded"} 4
fixpoint_tasks_inflight 1
fixpoint_instance_info{bus="redis",cancel="redis",cases="milvus+async",instance="wrk1",lock="redis",model="...",queue="rabbitmq",worker="true"} 1
```

**worker 也有自己的只读指标端口**（`WORKER_METRICS_ADDR`，默认不监听）：worker 不接业务 HTTP，但它恰恰是按 CPU 扩的那一层，「处理了多少、现在几个在跑」不该只能靠数日志。同一个进程里 API 与 worker 共用一张指标注册表，一次抓取就能看到两边。

三个刻意的细节：标签用**路由模板**而不是真实路径（否则 `/tasks/<每个 uuid>` 各生成一条时间序列，几个调用方就能把基数撑爆，404 统一归到 `unmatched` 桶）；**耗时按 `(方法, 路由)` 聚合**，状态码只留在计数里——同一路由的 200 和 401 如果各出一条 `_sum`/`_count`，标签组合就重复了，抓取端会整批报错而不是只丢一条；`duration_ms` 用毫秒整数而不是 slog 的 `Duration`（后者编码成纳秒，Loki 里写 `| json | duration_ms > 1000` 时很难受）。



---

## 数据库表

只存「能被查到、能被统计」的东西。agent 的中间推理过程也要落库，否则出了问题无法复盘 —— 自动改代码最贵的成本是「不知道为什么改错了」。

### `task` — 修复任务主表

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `VARCHAR(36)` PK | 任务 ID（UUID） |
| `repo_path` | `VARCHAR(512)` | 目标仓库绝对路径 |
| `problem` | `TEXT` | 问题描述 |
| `kind` | `VARCHAR(16)` | 任务类型：`fix`（修 bug）/ `verify`（只验证），默认 `fix` |
| `status` | `VARCHAR(16)` | `pending/running/succeeded/failed/canceled` |
| `stage` | `VARCHAR(16)` | 失败卡在哪个阶段：`build/vet/test/done` |
| `ok` | `TINYINT(1)` | 是否通过验证 |
| `steps` | `INT` | ReAct 轮数 |
| `elapsed_ms` | `BIGINT` | 总耗时 |
| `model` | `VARCHAR(64)` | 使用的模型 |
| `api_key` | `VARCHAR(64)` | 提交方标识（调用方名字）；用于并发配额 |
| `summary` | `TEXT NULL` | 模型最终结论 |
| `diff` | `MEDIUMTEXT NULL` | 生成的补丁（已过滤二进制） |
| `base_commit` | `VARCHAR(40)` | 补丁所基于的提交（worktree 创建时的 HEAD）；`verify` 任务为空 |
| `retry_of` | `VARCHAR(36)` | 续跑自哪次修复，指向该链的第一次尝试；空表示首次 |
| `resumed` | `TINYINT(1)` | 是否真的复用了上一次失败留下的工作区 |
| `error` | `TEXT NULL` | 失败原因 |
| `created_at` / `updated_at` | `DATETIME(3)` | 毫秒精度 |

索引：

- `idx_task_status_created (status, created_at)` — 列表页按状态过滤 + 时间排序
- `idx_task_repo (repo_path(191))` — 按仓库查历史；路径用前缀索引，避免长路径把索引键撑大
- `idx_task_created (created_at)` — 纯时间序分页
- `idx_task_api_key_status (api_key, status)` — 并发配额查询正好是这两列的组合过滤
- `idx_task_retry_of (retry_of)` — 按修复链聚合「这个 bug 一共试了几次」


### `task_step` — 执行步骤（审计与复盘）

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `BIGINT` PK AUTO_INCREMENT | 自增主键；同时作为 SSE 事件 `id` 用于去重 |
| `task_id` | `VARCHAR(36)` | 关联任务 |
| `seq` | `INT` | 第几轮 |
| `kind` | `VARCHAR(24)` | `think/tool_call/tool_result` |
| `tool_name` | `VARCHAR(64)` | 工具名 |
| `content` | `MEDIUMTEXT NULL` | 内容（单条已截断，防撑爆） |

索引 `idx_step_task (task_id, seq)`：SSE 回放按 `task_id` 取、按 `seq` 排序，正好覆盖。
注意同一轮的多个工具调用 `seq` 相同，所以查询用 `ORDER BY seq, id` 保证顺序稳定；SSE 去重也必须用 `id`，不能用 `seq`。

表结构由 `migrations/001_init.sql` 显式定义，**不用 gorm AutoMigrate** —— 建表语句要能被 review、能进变更评审，而不是运行时猜出来的。

---

## 核心设计取舍

**1. 判定权在 verify，不在模型。**
模型说「已修复」不算数，只有 `go build → vet → test` 全绿才算。这条是整个项目的地基，所有其他设计都为它让路。

**2. 隔离用 worktree，不用分支，也不用拷贝。**
`git worktree add --detach` 秒级创建、共享对象库、失败直接删目录。拷贝整个仓库慢且容易漏 `.git`；切分支会污染主工作区，并发任务还会互相踩。

**3. 防作弊靠工具层，不靠 prompt。**
prompt 里写「不要改测试」是建议，工具层直接拒绝写 `*_test.go` 才是约束。同理 `run_cmd` 用白名单而非黑名单，并显式拒绝 `&& || ; | & > < \` $(` —— 只校验前缀的话，`go build ./... && rm -rf /` 能直接过去。

**4. 事件总线抽象成接口，Redis 只是其中一种实现。**
`broker.Bus` 有 Redis 与进程内两套实现。三期要换 RabbitMQ 时不用动 SSE 与 agent 代码。

**5. 分布式锁的三件事缺一不可。**
带 TTL（否则进程被 kill 就永久死锁）、Lua 比较删除（否则会删掉别人的锁）、看门狗按 TTL/3 续约（一次修复动辄一分钟，固定 TTL 要么死锁窗口大、要么任务跑一半锁没了）。

**6. 锁丢失就取消任务，不硬着头皮继续。**
互斥前提没了，继续改文件可能和另一个实例撞车。`Handle.Lost()` 关闭 → 取消 ctx → agent 中止。

**7. 加锁顺序：仓库锁 → 并发闸门 → 跑 agent。**
反过来会让排队等锁的任务白占一个 worker 槽位，把整台机器的吞吐拖死。

**8. SSE 三层兜底，顺序不能换。**
先订阅 → 再回放落库步骤 → 定时回查状态。反过来，「查库」与「订阅」之间产生的事件会永久丢失；而 Pub/Sub 不保存历史，订阅晚于 `Finish` 就永远等不到 `done`，必须靠状态回查收尾。

**9. 丢实时事件可以接受，阻塞 agent 不可以。**
订阅者积压时直接丢消息 —— 少一条日志远好过整条任务卡死。客户端重连能拿到完整历史。

**10. 派发走 MQ，不走 goroutine。**
`go s.runTask(...)` 的问题不是并发，是**协程随进程消失**：重启后任务凭空没了，用户看到永远停在 running 的进度条。消息在 broker 上持久化，消费者死掉未 ack 的消息会被重投给别的实例，这才是「重启不丢任务」的正解。

**11. 队列四件套：quorum + delivery-limit + prefetch + 发布确认。**
经典队列靠定期刷盘，节点异常可能丢消息，所以用基于 Raft 的 quorum 队列；`x-delivery-limit=3` 让必崩的毒丸消息在三次投递后进死信，而不是把 worker 反复拖死；`prefetch` 是并发闸门的正确位置 —— 一期的进程内信号量只能约束单进程，prefetch 随实例数自然放大。发布确认是为了让「投递成功」有依据：只发不等时，broker 半死、队列被删、磁盘写满全都会返回成功，任务照样停在 pending —— 等于把「重启丢任务」换了个位置重演。代价是每次投递多等一次 Raft 落盘（本机 0.4ms → 9ms），提交是低频操作，这个代价值得。

**12. 幂等靠终态检查，不靠消息去重。**
消息重投无法完全避免（ack 丢失、进程被 kill）。所以 `runner.Handle` 第一件事是查任务状态，已是终态就跳过并 ack。比起引入去重表，这个检查更简单，也更贴合「任务状态本来就存在库里」这个事实。

**13. 进程退出时把任务交还队列，而不是判死。**
优雅关闭时正在跑的任务会被中断。这时不能把任务标成 failed —— 它没做错什么。正确做法是 `Nack(requeue=true)`，让别的实例接手；即使任务其实已经跑完，重投也会被终态检查挡掉。

**14. 密钥比较必须常量时间，且不提前 return。**
用 `==` 逐字节比较，攻击者能靠响应时间差一个字符一个字符猜出密钥。这里先各自 sha256 再 `subtle.ConstantTimeCompare`，顺带让密钥长度也不再泄漏；遍历全部候选只累积结果、不命中就返回，避免「第几个 key 匹配」通过耗时暴露。日志与限流桶里只用调用方名字或摘要前缀，明文密钥不落任何地方。

**15. 鉴权必须排在限流之前。**
反过来的话，未认证请求也会消耗配额 —— 攻击者不带密钥就能把合法调用方的桶打空，限流反而成了放大器。顺序错了比没有限流更糟。

**16. 两个桶，不是一个。**
`POST /tasks` 一次要起 worktree 并编译整个仓库，和「查一下任务列表」不是一个量级。共用一个桶的话，前端轮询几次就把提交额度吃光了。所以通用桶和提交桶分开，各自独立计数。

**17. 令牌桶放 Redis，用 Lua 保证原子。**
读令牌、算补充、扣减、写回如果分开发命令，两个并发请求会读到同一个旧值、双双放行——限流器在高并发下直接失效。Redis 单线程执行脚本，天然把这四步合成一个原子操作。用令牌桶而不是固定窗口，是因为固定窗口在边界会放行两倍流量（59 秒打满 + 61 秒再打满），对提交任务这种贵操作是致命的。

**18. 限流器故障时放行，不是拒绝。**
Redis 抖一下就把整个 API 变成 503，代价比短暂失去限流大得多。所以脚本报错时记日志并放行（fail open）。这是可用性优先的取舍，不是疏忽——真要严格，应该让 Redis 成为硬依赖并在启动时就拒绝服务。

**19. 并发上限与限流是两个约束，不能合并。**
限流管「入口速度」（每分钟能提几次），并发上限管「同时在跑的量」（队列里堆了多少）。只做限流，一个调用方仍能按 `task_rpm` 持续提交把队列堆满；只做并发上限，短时间的高频请求还是会打到数据库。两个都要。

**20. 并发上限从库里数，不用 Redis 计数器。**
「同时有多少任务没跑完」这个事实本来就在 `status` 字段里。从库里数最准，而且任务一终态计数自动就降了——不需要任何显式的加减。Redis 计数器在 worker 被 kill 时会泄漏，得靠 TTL 兜底，反而更脆。代价是「查计数 + 建任务」不原子，所以用一把短命的分布式锁包起来（复用仓库锁那套基础设施）。**锁必须包住落库，不能只包住查询**：只查不建的话，锁一放两个并发请求就会读到同一个 `limit-1`，双双通过，锁白加了。这一点是被真机打脸之后才改对的（8 个并发、上限 1，旧写法放行了 2 个）。

**21. 案例库是增强，不是依赖。**
Redis / MySQL / RabbitMQ 挂了都必须启动失败——它们承载的是正确性（事件、状态、任务不丢）。Milvus 挂了只关掉召回：顶多回到没有提示的老样子，修复本身照常。所以 `buildCases` 连不上时打日志降级，而不是 `Fatal`。

**22. 不引 Milvus 的 gRPC SDK。**
建集合 / 插入 / 检索这三个动作，Milvus 2.4+ 的 RESTful 接口完全够用。少引 SDK 就少几十个传递依赖（grpc、protobuf、gogo…），编译更快、升级面更小。这套需求不值得为「用官方 SDK」付出那个依赖面。

**23. 向量模型用本地 Ollama，不走云服务。**
问题描述里常带着内部代码、报错栈、表名，这些不该发给第三方。bge-m3 中英混排、1024 维，本机 CPU 上一条几百字的文本几百毫秒，够用。模型维度**启动时实测**而不是写死 1024——换个模型就悄悄错位，是最难查的那类 bug。

**24. 阈值属于 embedder，不属于全局配置。**
不同模型的分数分布完全不同：哈希 n-gram 的「相似」大概 0.4~0.7，bge-m3 的「无关」就已经 0.44。用一个全局默认值必然对某一方失效，所以 `Embedder.DefaultThreshold()` 由实现自己给，配置里显式写了才覆盖。

**25. 换 embedder 会在启动时被维度校验拦下。**
从哈希（512 维）换成 bge-m3（1024 维），旧集合里的向量不能复用。不校验的话，每条写入都会失败在 Milvus 深处，报错完全看不出是「维度不匹配」。现在启动就报「集合是 512 维，当前 embedder 是 1024 维，请删集合或换 CASE_COLLECTION」。

**26. 三个入口共用一条执行路径。**
MCP、CLI、队列原本各调各的引擎：HTTP 那条有仓库锁和案例召回，编辑器里点一次 `fix_bug` 却是裸跑——同一个仓库被两个入口同时改，只差一次巧合。现在 `runner.Fixer` 是唯一入口，`Request` 里刻意不带 store / bus（任务记录与事件推流是 HTTP 才有的概念），三个入口才谈得上真正共用一套逻辑。顺带的好处是 CLI 上修好的问题会进案例库，下次 HTTP 任务能召回。

**27. 取消要改库，也要发信号。**
改库只能拦住还没被取走的任务；已经跑起来的那个在另一个实例上，它不会去轮询数据库。所以取消 = 落成 `canceled` + Redis 信号：`PUBLISH` 叫醒正在跑的实例（延迟最低），`SET` 留存 24 小时让排队中的任务被取出来时也能看到（只广播会丢掉排队窗口，只写 key 则要等下一轮轮询）。另外取消**不记成 failed**：取消不是失败，混进失败率会让统计和排查都变味。

**28. 只读操作也不该同步跑。**
`/verify` 最长 300 秒，同步执行等于把一个只读操作压到接请求的进程上，纯 API 实例（`WORKER=false`）更是根本不该有执行能力。改成任务后，API 层连 `*agent.Engine` 都不再持有——这一层一行执行代码都没有，才谈得上「API 轻量」。改完还白捡三件事：可取消、有 SSE、结果落库可查。

**29. 指标手写，不引 client_golang。**
只有三个指标（HTTP 计数/耗时、任务统计、实例身份），引 Prometheus 客户端要多十几个传递依赖，还得接受它的全局注册表（测试之间会互相污染）。手写文本格式几十行，够用且可控。两个必须做对的地方：标签用路由模板而不是真实路径（否则 `/tasks/<每个 uuid>` 各生成一条时间序列，几个调用方就能把基数撑爆），以及耗时按 `(方法, 路由)` 聚合——同一路由的 200 和 401 如果各出一条 `_sum`/`_count`，标签组合就重复了，抓取端会整批报错而不是只丢一条。

**30. 案例必须能撤，也必须有保留期。**
案例是「下次给模型看的教材」，教错了比没有更糟：一条错误的案例会持续影响后续所有相似任务，而人只能干看着。所以既有 `DELETE /cases/:id` 下架，也有 `CASE_RETENTION_DAYS` 定期清理。实现上有个真机的坑：Milvus 的删除是逻辑删除，`deleteCount` 会把已删除的行再匹配一次——拿它当存在性判断，「重复下架」也会报成功。现在先 query 确认存在再删，query 走 Strong 一致性。

**31. 遗留 worktree 靠「年龄」判定，不靠「谁在持有」。**
进程被 kill 时 `Workspace.Close` 没机会执行，留下目录和 `.git/worktrees` 注册项。Windows 上要判断「谁持有目录」得遍历句柄表，代价远超收益；而一次修复的硬上限是 30 分钟，门槛取 1 小时就足够安全。顺序是「先读 `.git` 反查仓库，再删目录」——删完就再也读不到那个文件了。

**32. 案例写入异步，召回仍然同步。**
写一条案例要先算向量（本地 bge-m3 几百毫秒）再插 Milvus，这段耗时原来挂在任务收尾上——用户已经看到「修复成功」，连接却还没断。现在 `Add` 只入队，`Close` 时排空。但 `Recall` 绝不能异步：任务开工前就要拿到提示，排队等于白等一轮。队列满时**丢新的不阻塞**，因为少存一条案例远好过让修复任务卡在收尾。

**33. 调用方标识用名字，不用密钥摘要。**
一开始标识是「密钥 sha256 的前 8 位」，看起来很安全，但它把「换密钥」变成了灾难：摘要一变，限流桶和并发配额全部重置——轮换期间正好能刷一波，而那恰恰是最需要限流生效的时候。改成用名字之后，同名挂新旧两把密钥就自然指向同一个调用方、共用同一份额度，轮换变成「加一条 → 客户端切换 → 删一条」。名字本来就不是秘密（配置里有、启动日志里也打印），用它当标识不多泄漏任何东西；`Key` 结构体里依然没有 Secret 字段。

**34. 追踪自己写，不引 OTel SDK。**
这个项目没有 collector、也没有 trace 后端，把 SDK 引进来只会得到「spans 生成了一堆、没人收」的结果，还多十几个依赖。真正有价值的部分是**跨进程把同一次请求串起来**，而那部分就是 W3C `traceparent` 的解析与注入——几十行，格式是公开标准，将来要接 Jaeger/Tempo 时把这两个包换成 OTel SDK 即可，埋点位置不用动。span 走结构化日志输出，Loki/ELK 按 `trace_id` 一过滤就是完整时间线。

**35. 指标注册表共用，但每个进程各暴露一份。**
API 与 worker 用同一套指标代码，却各自暴露 `/metrics`——因为「这个数字是哪个实例的」本身就是要看的信息。同一个进程既接 HTTP 又消费队列时（默认配置）共用一张注册表，一次抓取能看到两边；拆开部署时两个端口各看各的，`fixpoint_instance_info` 里的 `worker` 标签能一眼区分。worker 的端口默认不开：同一台机器起多个 worker 会抢端口，要不要暴露由部署方式决定。

**36. 补丁必须带基线，落地要过四道闸门。**
diff 只是一段文本，脱离基线没有意义：既判断不了「现在还能不能打上」，也说不清改动发生在哪个版本。所以任务在建 worktree 的那一刻就记下 HEAD，应用前先比对当前提交——不一致直接拒绝，而不是赌它「大概率能对上」。落地本身分三步：`--numstat` 解析、`--check` 试运行、最后真写，前三步任一失败仓库一个字节都不变。`--ignore-whitespace` 是有意的宽容：CRLF 与 LF 的差异来自工作区配置，不是补丁的错误，为此拒绝应用等于把环境问题甩给用户。另外补丁只打回任务自己的仓库，不接受调用方另指路径——少一个能打错的地方。

**37. 失败的现场留着，成功的现场删掉。**
一次修复失败的成本是一万多 token 加几十秒编译，而前面几轮定位到的东西全在那些改动里。所以只要这次没有成功——验证没过、模型报错、轮数用尽——就保留工作区，下一次续跑在同一个副本里接着改；成功则照删。这里踩过一个坑：早期只在「验证失败」那条路径上设置保留标志，模型中途报错时走的是提前返回，defer 照样把现场删了，而那种失败恰恰最需要续跑。现在默认按「失败就留」处理，只有调用方明确取消、或一步都没走成才清理。续跑也不是无脑继续：提示词里带上「上次卡在哪、失败信息是什么」，并要求它先看清已改内容再决定继续还是回退，否则模型容易把两个方向叠在一起。

**38. 按「链」组织续跑，不按「上一次」。**
续跑的 `retry_of` 指向这条链的**第一次尝试**，不是直接父任务。指向第一次，整条链就能用同一个值聚合——「这个 bug 一共试了几次」是一句 `COUNT` 而不是递归查询；工作区也按它命名，所有尝试共用一份现场。指向父任务则要沿链回溯，每加一层多一次查询，收益却没有。同一条链同时只允许一个尝试在跑，因为并发的两次续跑读的是同一个工作区，后一份会在前一份没跑完的中间状态上动手。

**39. 清理要跟着生命周期走，不能只靠启动扫一次。**
以前失败也删工作区，遗留只可能是进程被 kill 造成的，所以启动时 `Sweep` 一次就够。现在失败会主动保留现场，一个跑几个月不重启的实例就会一直攒目录。改成 worker 每小时扫一次，并且**复用现场时刷新目录时间戳**——清理器只按年龄判断「有没有人要」，不刷新的话，正在里面干活的目录会被另一个实例的清理器整个删掉，报错还完全对不上原因。

**40. 编译产物不许落在被测仓库里。**
`/verify` 直接跑在用户的原仓库上，而 `go build ./...` 会把 main 包的二进制写到当前目录——验证一次污染一次，还会混进之后的 diff 统计。所以 build 阶段用 `-o <临时目录> ./...` 把产物挪出去；纯库模块会因此报 `no main packages to build`，那不是编译失败（类型检查已经做完），按通过处理。这两个坑各踩过一次：先是产物污染，改成不带 `-o` 之后，又变成「所有库项目都判编译失败」。

**41. SSE 去重用落库主键，不用轮次序号。**
`seq` 是「第几轮」，同一轮的多个工具调用/结果共享同一个值；拿它去重会把同轮其余事件全丢掉。现在事件落库后带 `task_step.id` 广播，SSE 的 `id:` 与回放共用同一个值，服务端在单条连接内也按它去重。

**42. 终态落库失败要重试，重试完还失败就进死信。**
任务跑完、消息 ack、终态却没写进去，任务会永远停在 running，而且日志里干干净净。现在 `persistTerminal` 重试一次，仍失败就返回 error 交给队列进死信；宁可多一条死信，也不要一个静默卡住的任务。

**43. 命令超时要杀整棵进程树，输出要有上限。**
`go test` 会拉起测试二进制，只 kill 直接子进程会留下孤儿占着工作区文件；Windows 用 `taskkill /T`，Unix 用进程组 SIGKILL。输出先截到头尾各 256KB 再解析，避免一次失败的测试把进程内存撑爆。

**44. 配置越界在加载时回落，不带进运行时。**
SSE 回查间隔为 0 会让 `time.NewTicker` panic，锁 TTL 为 0 会让所有任务拿不到锁，验证超时为 0 会让验证立即超时。`Load` 统一把非法值回落到默认值；只处理「非法」——0 本身有意义的等待、预算、配额保持原样。





---

## 实测数据

环境：Windows 11 + Docker（redis:7-alpine / mysql:8.4 / rabbitmq:4-management），模型 `deepseek-v4.1-flash`。
Fixture：`D:/tmp-codebug-fixture`，折扣边界 `>` 应为 `>=`，补丁 2 行。

| 场景 | 结果 |
|---|---|
| CLI `cr fix` | 7 轮，48.1s，修复正确 |
| HTTP + SSE（单实例） | 7 轮，36.6s，`succeeded`，成功率 100% |
| **跨实例 SSE**（提交给 A，SSE 连 B） | 20.8s，18 条事件（3 think / 7 tool_call / 7 tool_result），`succeeded`，6 轮 |
| **仓库锁**（同一仓库并发提交 A、B） | B 排队 23.98s 后拿到锁；两任务串行 46.7s（并行约 22s） |
| **看门狗续约** | TTL=1s，持有 2.5s 后锁仍在，剩余 TTL 826ms |
| **API / Worker 拆分** | 提交给 `WORKER=false` 的实例 A，由独立 `worker.exe` 执行；A 全程零执行，SSE 仍收到 18 条事件，21.1s 完成 |
| **Worker 中途被 kill** | 未 ack 的消息在心跳超时后重投（日志 `重投=true`），任务最终 `succeeded`、队列清空；同一条 SSE 连接跨越了崩溃与重启 |
| **鉴权** | 无密钥 / 错误密钥 → 401 + `WWW-Authenticate`；`Bearer` 与 `X-API-Key` 两种写法都通；`/healthz` 免鉴权 |
| **限流**（demo key `task_rpm=2`） | 连续提交 3 次 → 202 / 202 / 429，`Retry-After: 30`、`retry_after_ms: 29724` |
| **限流隔离** | 提交桶打满后 `GET /tasks` 仍 200；另一个调用方 `ci` 照常 202（不连坐） |
| **并发上限**（`MAX_INFLIGHT_PER_CALLER=1`） | 任务在跑时再提交 → 429 `{"error":"该调用方在跑的任务数已达上限","inflight":1,"max":1}` |
| **案例召回**（换说法描述同一 bug） | 哈希向量：库里 1 条时召回 1 条（0.471）；bge-m3：字面几乎不重合也能召回（0.689） |
| **语义 vs 词面**（同一对文本） | 哈希 0.361 / bge-m3 0.733——这就是换真模型的意义 |
| **阈值可用性** | bge-m3：相似 0.733、无关 0.443，阈值 0.62 卡在中间 |
| **案例可见性** | SSE 里出现 `hint` 事件（恰好一次）；`/tasks/:id/steps` 第一条是 `seq=0 kind=hint` |
| **维度校验** | 512 维集合 + 256 维 embedder → 启动即报「请删除该集合或改用其它 CASE_COLLECTION」 |
| **取消**（任务跑起来 10s 后点取消） | 同一秒内 worker 收到信号并中止，状态停在 `canceled`（`error=调用方取消`），未误判为 `failed`；`/healthz` 的 `cancel` 字段为 `redis` |
| **`/verify` 异步化** | HTTP 302ms 返回 202（`kind=verify`），worker 33.1s 跑完 `succeeded`；同参数的同步版本要占住连接 30s 以上 |
| **MCP / CLI 共用内核** | `cr verify -repo .` 启动日志可见 `仓库锁走 Redis SET NX PX` 与 `已连接 Milvus`——CLI 和 worker 抢的是同一把锁 |
| **可观测性** | `/metrics` 输出 HTTP 计数/耗时 + 任务统计 + 实例身份；同一路由 200 与 401 的耗时合并为一行 `_count 2`，计数仍按 code 分开 |
| **案例下架** | `DELETE /cases/<id>` → 200 `deleted:1`，Milvus 里查不到了；重复下架 → 404（第一版返回 200，被真机打脸，见「核心设计取舍 30」） |
| **保留期清理** | 90 天前的案例被删、当天的留下；保留期配 0 时一次都不清理 |
| **遗留 worktree** | 建 worktree 后不 Close（模拟被 kill）→ 目录时间拨回 2 小时 → `Sweep` 后目录消失且 `git worktree list` 只剩主工作区 |
| **案例写入异步化** | 日志顺序变成「已排队写入」→「任务完成」→「已存入案例库」，收尾路径不再等算向量与插库；`/healthz` 显示 `milvus+async` |
| **worker 指标** | API 实例（`WORKER=false`）+ 独立 worker（`WORKER_METRICS_ADDR=:19091`）：worker 侧 `worker_tasks_total{succeeded}=1`、`worker_tasks_active=0`，API 侧只有 HTTP 计数，两边任务统计与实例身份格式一致 |
| **跨进程追踪** | 客户端带固定 `traceparent` → API 的 `http` 行与 worker 的 `task.done` / `span.end` 行 `trace_id` 完全一致（`4bf92f35…`），worker 的 `parent_span_id` 指回 API 那一段 |

| **密钥不外泄** | Redis 桶名只有调用方名字（`fixpoint:rl:task:demo`），全仓库与日志中无明文 |
| **密钥轮换** | 同名两把密钥都通过鉴权、`Callers()=1 / Len()=2`；各请求一次后第 3 次 429（共用同一份额度） |
| `GET /api/v1/stats` | `{"total":3,"succeeded":3,"success_rate":1,"avg_steps":6,"avg_elapsed_ms":21546,"avg_tokens":13200,"total_cost_micros":39600,"total_cost_yuan":0.0396}` |
| **评估集**（`cmd/eval`，5 个带测试的已知 bug） | 5/5 通过；平均 6 轮 / 49.6s / 13.2k tokens；每个用例都真跑满 2 条断言才被判通过；补丁均 1 文件 2~5 行 |
| **验收守卫** | 零测试仓库 `tests_run=0`，`REQUIRE_TESTS=true` 时判 `notests`；补丁超 10 文件 / 400 行判 `scope`；两者都不再混进成功 |
| **补丁落地** | 真实修复产出的补丁在 CRLF 工作区 `git apply --check --ignore-whitespace` 通过，应用后 `go test` 由 FAIL 转 `ok`；基线不一致时 409 且仓库零改动 |
| **失败续跑** | `TOKEN_BUDGET=1` → 判 `budget` 并保留工作区 `fixpoint-wt-<id>`；第二次 `resumed=true`、基线提交不变 |
| **build 产物的位置** | build 阶段用 `-o <临时目录> ./...` 把二进制挪出被测仓库；纯库模块会报 `no main packages to build`，那不是编译失败（类型检查已经做完），按通过处理 |
| **成本计量** | 任务记录 `prompt_tokens / completion_tokens / total_tokens / cost_micros`；成本存整数微元（1 元 = 1e6），能直接 `SUM` / `AVG`。未配单价时为 0，表示「只记量、不计价」 |


## 测试

```bash
# 评估：真调模型，跑一组已知 bug，输出成功率 / 平均轮数 / 耗时 / 成本
# 5 个用例约 4 分钟。用例目录含 go.mod + problem.txt 即被识别。
go run ./cmd/eval
go run ./cmd/eval -only 01 -json eval/last.json   # 只跑一个，并留明细

go test ./...                                   # 单测，无需中间件（miniredis 兜住 Redis 逻辑）

# 集成测试（未设环境变量则自动跳过）
$env:REDIS_ADDR="127.0.0.1:6379"
go test ./internal/broker/ ./internal/coord/ -run Integration -v

$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
go test ./internal/store/ -run MySQL -v

$env:RABBITMQ_URL="amqp://codebug:codebug123@127.0.0.1:5672/"
go test ./internal/queue/ -run Integration -v

$env:MILVUS_ADDR="127.0.0.1:19530"
go test ./internal/cases/ -run Milvus -v

$env:OLLAMA_URL="http://127.0.0.1:11434"
go test ./internal/cases/ -run Ollama -v
```

覆盖的关键行为：工具越界与命令注入拒绝、CRLF 兼容、SSE 回放/实时/回查三条路径、`done` 不重复、跨实例 Pub/Sub、锁互斥/超时/取消/防误删、看门狗续约、gorm 的 NULL 列与 `clientFoundRows` 语义、建表脚本可重放（含 002/003/005/006/007 迁移）、队列投递/消费/背压、**断连后消息重投**、毒丸消息进死信、终态任务的幂等跳过、投递失败落成 failed、密钥解析与常量时间比对、令牌桶突发/补充/隔离、**多实例共享同一份配额**、鉴权先于限流、提交桶与读桶互不连坐、并发配额按调用方隔离且终态自动释放、向量归一化与相似度排序、低分案例被过滤、案例库故障不影响修复、**真模型的语义区分能力**、维度不匹配的启动拦截、**取消信号**（跨实例送达 / 排队窗口留存 / 重复取消幂等 / 不误判为失败）、**verify 任务走队列且不碰修复引擎**、三入口共用执行内核（锁 + 召回 + 存案例）、**Request-ID 生成与沿用**、**指标不重复标签、404 归桶、标签转义**、**案例下架与保留期**（真 Milvus：删后不再召回、重复下架报 0）、**遗留 worktree 清理**（含「刚建的不许动」）、**案例写入异步**（不阻塞 / 队列满丢弃 / 关闭排空）、**prompt 注入**（无案例时不出现案例小节、截断不劈开多字节字符）、**配置解析**（非法输入回落默认值、`.env` 不覆盖真实环境）、**指标注册表**（标签顺序归一化、summary 的 `_sum`/`_count`、并发计数不丢样本）、**traceparent**（合法/非法矩阵、链路延续、span 父子关系、乱传头不影响请求）、**日志注入**（`trace_id`/`request_id` 自动补、`log.Printf` 桥接成 JSON）、**补丁下载与应用**（未结束 409 / 无补丁 404、基线漂移拒绝且仓库零改动、末尾说明行不被当成残缺 hunk、非 diff 输入被拒）、**编译产物**（验证后仓库不多出文件、纯库模块不判编译失败）、**失败续跑**（复用同一目录且改了一半的内容还在、跨仓库复用被拒、目录不存在回落新建、复用刷新目录时间戳、排队等锁期间已有结论就弃跑、同一条链 8 个并发只建 1 条）。

`internal/` 下除 `cmd/` 外每个包都有测试。

CI 见 [`.github/workflows/ci.yml`](.github/workflows/ci.yml)：只跑 `windows-latest`，阻塞门禁是 gofmt → build → vet → test（集成测试在 CI 里没有中间件，会自动 `t.Skip`）。`golangci-lint` 单独一个 job，暂时 `continue-on-error`——它的配置还没在本地验证过（这个环境的模块解析装不上 golangci-lint），先让它跑出基线，清干净再转阻塞。





---

## 已知限制

如实写，不包装成分布式：

- **Pub/Sub 不保存历史**，`done` 可能丢失，靠 SSE 定时回查状态兜底（默认 10s）。所以极端情况下连接关闭最多延迟一个轮询周期。
- **实时事件在订阅者积压时会被丢弃**（刻意的取舍），客户端重连可拿全量历史，但断连期间的实时事件不会补发。
- **锁丢失会中止任务**，但已写进 worktree 的改动不会回滚。失败时 worktree 会**保留**供续跑（成功时删除），主仓库始终零污染。
- **失败现场只保留 1 小时**：worker 每小时 `Sweep` 一次，清掉年龄超过 1 小时的目录。超过这个窗口再续跑，会退化成从 HEAD 重跑，任务的 `resumed` 会如实记成 `false`。
- **续跑按链幂等**：同一条修复链上还有任务在跑时，新的续跑会被拒（`409` + `active`）。这条保护由一把按链名的短锁兜着，锁服务不可用时放行，极端情况下仍可能多建一条——和并发配额一样的 fail-open 取舍。
- **没有延迟重试**。任务失败直接进死信队列，不做退避重试（RabbitMQ 原生延迟需要 `delayed-message-exchange` 插件）。
- **网关不回 usage 时 token 预算无法生效**：某些 OpenAI 兼容网关不返回用量，此时 token / 成本为 0，报告里 `usage_known=false`，配置的 `TOKEN_BUDGET` 不会触发，只会在日志里告警。轮数上限仍然是硬兜底。
- **终态落库失败会进死信**：任务跑完但状态写不进去时，`persistTerminal` 重试一次，仍失败就返回错误让队列转入死信。任务可能停留在 running，需要人工核对——这比静默 ack 后永远查不到原因好。
- **消息重投会让同一条 SSE 连接收到两轮事件**，但每条落库事件都有唯一的 `id`（`task_step.id`），客户端按 `id` 去重即可；`seq` 只是轮次，同一轮可能有多条事件共享它。
- **鉴权只有 API Key**。没有 OAuth / JWT / 签名，密钥也没有过期时间。轮换只能做到「不停机」：同名挂新旧两把密钥 → 客户端切换 → 撤掉旧的，每一步都要改配置重启（没有热加载）。
- **没配 Redis 时限流与并发配额都会退化**：限流按实例数放大，并发配额的锁只在本进程内有效。多实例部署必须配 Redis。
- **案例清理只在 worker 的消费循环里跑**：纯 API 实例（`WORKER=false`）不清理；所有实例都停着的时候也不会清理。清理间隔 6 小时。
- **案例写入是异步的，队列满时会丢**：队列 64 条、单 worker，满了丢新的并记日志。进程被强杀（不是正常退出）时，队列里还没写完的案例会丢——正常退出会排空。
- **向量模型依赖宿主机上的 Ollama**。它不在 compose 里（避免重复下载 1.2GB 模型），所以本机得先 `ollama serve`；模型没起来时案例召回会降级为关闭。
- **bge-m3 在 CPU 上跑**，一条几百字文本几百毫秒；案例量大时写入会成为瓶颈，需要换 GPU 或异步写。
- **并发配额是软上限**：检查与建任务靠一把分布式锁包住，锁拿不到时放行（fail open），极端情况下会短暂超出。
- **取消信号在没配 Redis 时只能取消本实例上的任务**：多实例部署下用户点了取消、任务却跑在别的实例上，这次取消会静默失效。`/healthz` 的 `cancel` 字段会显示 `local`，看到它就该补 `REDIS_ADDR`。
- **取消与完成擦肩而过时按结果落库**：状态可能从 `canceled` 翻回 `succeeded`。宁可这样，也不丢掉一次已经跑完的真实修复。
- **指标是每实例的**：worker 的指标端口默认不开（要设 `WORKER_METRICS_ADDR`），跨实例看总量得靠 Prometheus 按实例抓取后聚合。
- **追踪没有瀑布图**：只有 `traceparent` + span 日志，没有 OTel 的采样、批量上报与跨语言语义约定。要看「哪个 span 慢」得自己按 `duration_ms` 排序；要接 Jaeger/Tempo 得把 `internal/obs` 里的追踪换成 SDK。
- **日志没有采样与分级落盘**：全量写 stderr，靠采集端处理；`debug` 级别的日志量没做过压测。
- **golangci-lint 还没进阻塞门禁**：见「测试」一节，配置未在本地验证过，先只报告不拦合并。
- **只支持 Windows**。worktree、路径处理、`run_cmd` 的 `cmd.exe` 白名单都按 Windows 写的；也因此没有 Dockerfile——容器跑的是 Linux 用户态，一个跑不起来的镜像只是摆设。跨平台需要一轮真正的适配。

## 路线图

1. **密钥热加载** —— 轮换已经能不停机，但每一步还得重启；重读 `.env` 才彻底免重启（Windows 上没有 SIGHUP，得走管理接口）
2. **golangci-lint 转阻塞** —— 基线清零后摘掉 `continue-on-error`
3. **接 OTel（可选）** —— 需要采样、批量上报或瀑布图时，把 `internal/obs` 里的追踪换成 OTel SDK
4. **Linux/macOS 适配** —— 路径与命令白名单的平台差异，之后才谈得上 Dockerfile





---

## License

MIT
