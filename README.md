# codebug

> 自动改 bug 的 Go Agent：给它一个仓库和一段报错，它在隔离工作区里定位、改写、验证，**用 `go build → vet → test` 的真结果判定成败**，模型说了不算。

一个可以当成服务跑、也可以挂进 AI 编辑器的 Go Agent 内核。gin 服务端是主体，MCP Server 与 CLI 复用同一套内核。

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

    subgraph instA["实例 A · gin"]
        A1["createTask<br/>202 Accepted"] --> A2["runTask（goroutine）"]
        A2 --> A3["仓库锁<br/>SET NX PX + 看门狗"]
        A3 --> A4["agent 内核<br/>eino ADK"]
        A4 --> A5["verify<br/>build → vet → test"]
        A2 --> A6["broker.Publish"]
    end

    subgraph instB["实例 B · gin"]
        B1["streamEvents<br/>SSE"] --> B2["broker.Subscribe"]
    end

    subgraph mw["中间件（Docker）"]
        R["Redis 7<br/>Pub/Sub · 分布式锁"]
        M["MySQL 8.4<br/>task / task_step"]
    end

    subgraph iso["任务隔离"]
        W["git worktree<br/>detached HEAD"]
    end

    C1 --> A1
    C2 --> B1
    C3 -.复用内核.-> A4
    C4 -.复用内核.-> A4
    A6 --> R
    R --> B2
    B2 --> C2
    A2 --> M
    B1 --> M
    A3 --> R
    A4 --> W
    A4 --> A5
```

一次修复的时序：

```mermaid
sequenceDiagram
    autonumber
    participant U as 客户端
    participant S as 实例 A
    participant R as Redis
    participant G as Agent（eino ADK）
    participant W as worktree
    participant V as verify

    U->>S: POST /api/v1/tasks {repo, problem}
    S->>S: 落库 status=pending
    S-->>U: 202 {id, events 地址}
    S->>R: SET NX PX 仓库锁
    Note over S: 抢不到锁就在 REPO_LOCK_WAIT_SEC 内排队

    loop ReAct，最多 40 轮
        G->>W: list_dir / read_file / search
        G->>W: edit_file（拒绝 *_test.go）
        G->>W: run_cmd（白名单 + 无 shell 元字符）
        G->>R: Publish 事件
        R-->>U: SSE 实时推送（可来自任意实例）
    end

    S->>V: go build → vet → test
    V-->>S: 全绿 / 失败输出（压缩后）
    S->>S: 落库 status=succeeded|failed + diff
    S->>R: Publish done
    S->>R: 释放仓库锁（Lua 比较删除）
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
| MCP | modelcontextprotocol/go-sdk v1.8.0 | `fix_bug` / `verify_repo` 两个任务级工具 |
| 测试 | miniredis v2.41.0 | 内存 Redis 做单测，真中间件做集成测试 |

可选项（未接入）：Milvus 用于历史修复案例召回、RabbitMQ 用于替换 goroutine 队列。

---

## 目录结构

```
cmd/
  server/           HTTP 服务入口（gin，多实例）
  cr/               CLI：cr fix / cr verify
  mcp/              MCP Server（stdio）
internal/
  agent/            eino ADK 组装、system prompt、Fix 闭环、OnEvent 回调
  tools/            5 个工具 + 越界防护 + 命令白名单
  verify/           build → vet → test，失败输出压缩
  workspace/        worktree 生命周期、diff（过滤二进制）
  store/            Store 接口 + gorm/MySQL + 内存双实现
  broker/           事件总线接口 + Redis Pub/Sub + 进程内降级
  lock/             分布式锁接口 + Redis 实现 + 进程内降级
  api/              gin 路由、SSE、异步任务 + 并发闸门
  config/           环境变量 + .env 加载
  mcpserver/        MCP 工具实现
migrations/         建表脚本（Docker 首启自动执行）
docker-compose.yml  redis:7-alpine + mysql:8.4
```

---

## 快速开始

```bash
# 1. 起中间件（MySQL 首启自动建表）
docker compose up -d
docker compose ps          # 两个都 healthy 再继续

# 2. 配置凭据（密钥只放 .env，已在 .gitignore）
cat > .env <<'EOF'
OPENAI_BASE_URL=http://127.0.0.1:8788/v1
OPENAI_API_KEY=你的密钥
OPENAI_MODEL=deepseek-v4.1-flash
REDIS_ADDR=127.0.0.1:6379
MYSQL_DSN=root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local
EOF

# 3. 构建
go build -o bin/server.exe ./cmd/server
go build -o bin/cr.exe     ./cmd/cr

# 4. 跑起来
./bin/server.exe                                  # :8787
./bin/cr.exe fix -repo D:/tmp/fixture -problem "..."   # 或直接用 CLI
```

**不配中间件也能跑**：没有 `MYSQL_DSN` 用内存存储，没有 `REDIS_ADDR` 用进程内总线与锁，只是不能多实例。降级会打日志，不会静默。

多实例：

```bash
HTTP_ADDR=:8787 INSTANCE_ID=A ./bin/server.exe
HTTP_ADDR=:8789 INSTANCE_ID=B ./bin/server.exe
curl localhost:8787/healthz   # {"bus":"redis","lock":"redis","instance":"A",...}
```

`/healthz` 直接暴露 `bus` / `lock` 模式 —— 哪个实例漏配了 Redis，一眼就能看出来。

---

## 配置项

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `OPENAI_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI 兼容端点 |
| `OPENAI_API_KEY` | 空（必填） | 密钥，只走环境变量或 `.env` |
| `OPENAI_MODEL` | `deepseek-chat` | 模型名 |
| `HTTP_ADDR` | `:8787` | 监听地址 |
| `INSTANCE_ID` | 随机 8 位 | 实例标识，排障用 |
| `MAX_WORKERS` | `2` | 同时跑几个 agent（每个都要编译，别调大） |
| `AGENT_MAX_ITERATIONS` | `40` | ReAct 轮数上限，防死循环烧钱 |
| `AGENT_LLM_TIMEOUT_SEC` | `180` | 单次模型调用超时 |
| `AGENT_VERIFY_TIMEOUT_SEC` | `300` | 单次 go test 超时 |
| `MYSQL_DSN` | 空 | 为空则用内存存储 |
| `REDIS_ADDR` | 空 | 为空则总线与锁退化为进程内 |
| `REDIS_PASSWORD` / `REDIS_DB` / `REDIS_PREFIX` | 空 / `0` / `codebug` | 共用同一 Redis 时靠 prefix 隔离 |
| `REPO_LOCK_TTL_SEC` | `90` | 仓库锁过期时间，看门狗按 TTL/3 续约 |
| `REPO_LOCK_WAIT_SEC` | `180` | 抢不到锁最多排队多久，超时任务失败 |
| `SSE_POLL_SEC` | `10` | SSE 定时回查状态的间隔（Pub/Sub 无历史，需要兜底） |

---

## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/v1/tasks` | 提交修复任务，返回 202 与 SSE 地址 |
| `GET` | `/api/v1/tasks` | 任务列表（最近 50 条） |
| `GET` | `/api/v1/tasks/:id` | 任务详情（含 diff、summary、耗时） |
| `GET` | `/api/v1/tasks/:id/steps` | 执行步骤（审计用） |
| `GET` | `/api/v1/tasks/:id/events` | **SSE 实时事件流** |
| `POST` | `/api/v1/verify` | 只跑 build/vet/test，不改任何文件 |
| `GET` | `/api/v1/stats` | 成功率 / 平均轮数 / 平均耗时 |
| `GET` | `/healthz` | 健康检查 + 运行模式 |

```bash
curl -X POST localhost:8787/api/v1/tasks -H 'Content-Type: application/json' -d '{
  "repo": "D:/tmp-codebug-fixture",
  "problem": "满 200 应减 30、满 500 应减 80，但 200 和 500 没享受折扣"
}'
# {"events":"/api/v1/tasks/<id>/events","id":"<id>","status":"pending"}

curl -N localhost:8789/api/v1/tasks/<id>/events   # 换成另一个实例也照样能收到
```

SSE 事件类型：`history`（回放落库步骤）、`think`、`tool_call`、`tool_result`、`error`、`done`。

---

## 数据库表

只存「能被查到、能被统计」的东西。agent 的中间推理过程也要落库，否则出了问题无法复盘 —— 自动改代码最贵的成本是「不知道为什么改错了」。

### `task` — 修复任务主表

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `VARCHAR(36)` PK | 任务 ID（UUID） |
| `repo_path` | `VARCHAR(512)` | 目标仓库绝对路径 |
| `problem` | `TEXT` | 问题描述 |
| `status` | `VARCHAR(16)` | `pending/running/succeeded/failed/canceled` |
| `stage` | `VARCHAR(16)` | 失败卡在哪个阶段：`build/vet/test/done` |
| `ok` | `TINYINT(1)` | 是否通过验证 |
| `steps` | `INT` | ReAct 轮数 |
| `elapsed_ms` | `BIGINT` | 总耗时 |
| `model` | `VARCHAR(64)` | 使用的模型 |
| `summary` | `TEXT NULL` | 模型最终结论 |
| `diff` | `MEDIUMTEXT NULL` | 生成的补丁（已过滤二进制） |
| `error` | `TEXT NULL` | 失败原因 |
| `created_at` / `updated_at` | `DATETIME(3)` | 毫秒精度 |

索引：

- `idx_task_status_created (status, created_at)` — 列表页按状态过滤 + 时间排序
- `idx_task_repo (repo_path(191))` — 按仓库查历史；路径用前缀索引，避免长路径把索引键撑大
- `idx_task_created (created_at)` — 纯时间序分页

### `task_step` — 执行步骤（审计与复盘）

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `BIGINT` PK AUTO_INCREMENT | |
| `task_id` | `VARCHAR(36)` | 关联任务 |
| `seq` | `INT` | 第几轮 |
| `kind` | `VARCHAR(24)` | `think/tool_call/tool_result` |
| `tool_name` | `VARCHAR(64)` | 工具名 |
| `content` | `MEDIUMTEXT NULL` | 内容（单条已截断，防撑爆） |

索引 `idx_step_task (task_id, seq)`：SSE 回放按 `task_id` 取、按 `seq` 排序，正好覆盖。
注意同一轮的多个工具调用 `seq` 相同，所以查询用 `ORDER BY seq, id` 保证顺序稳定。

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

---

## 实测数据

环境：Windows 11 + Docker（redis:7-alpine / mysql:8.4），模型 `deepseek-v4.1-flash`。
Fixture：`D:/tmp-codebug-fixture`，折扣边界 `>` 应为 `>=`，补丁 2 行。

| 场景 | 结果 |
|---|---|
| CLI `cr fix` | 7 轮，48.1s，修复正确 |
| HTTP + SSE（单实例） | 7 轮，36.6s，`succeeded`，成功率 100% |
| **跨实例 SSE**（提交给 A，SSE 连 B） | 20.8s，18 条事件（3 think / 7 tool_call / 7 tool_result），`succeeded`，6 轮 |
| **仓库锁**（同一仓库并发提交 A、B） | B 排队 23.98s 后拿到锁；两任务串行 46.7s（并行约 22s） |
| **看门狗续约** | TTL=1s，持有 2.5s 后锁仍在，剩余 TTL 826ms |
| `GET /api/v1/stats` | `{"total":1,"succeeded":1,"success_rate":1,"avg_steps":6,"avg_elapsed_ms":20572}` |

## 测试

```bash
go test ./...                                   # 单测，无需中间件（miniredis 兜住 Redis 逻辑）

# 集成测试（未设环境变量则自动跳过）
$env:REDIS_ADDR="127.0.0.1:6379"
go test ./internal/broker/ ./internal/lock/ -run Integration -v

$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
go test ./internal/store/ -run MySQL -v
```

覆盖的关键行为：工具越界与命令注入拒绝、CRLF 兼容、SSE 回放/实时/回查三条路径、`done` 不重复、跨实例 Pub/Sub、锁互斥/超时/取消/防误删、看门狗续约、gorm 的 NULL 列与 `clientFoundRows` 语义、建表脚本可重放。

---

## 已知限制

如实写，不包装成分布式：

- **异步执行还是 goroutine + 信号量**，没有 MQ。进程重启会丢掉在跑的任务。三期换 RabbitMQ。
- **Pub/Sub 不保存历史**，`done` 可能丢失，靠 SSE 定时回查状态兜底（默认 10s）。所以极端情况下连接关闭最多延迟一个轮询周期。
- **实时事件在订阅者积压时会被丢弃**（刻意的取舍），客户端重连可拿全量历史，但断连期间的实时事件不会补发。
- **锁丢失会中止任务**，但已写进 worktree 的改动不会回滚 —— worktree 会被删除，主仓库始终零污染。
- **没有鉴权**。这是单机 demo，`/api/v1/*` 全部裸奔，别直接暴露到公网。
- **没有历史案例召回**。Milvus 那一层还没做，需要先攒够成功样本。
- **未在 Linux 上验证**。worktree、路径、命令白名单都按 Windows 调过，跨平台还需一轮适配。

## 路线图

1. **RabbitMQ 异步队列** —— 替换 goroutine + 信号量，解决重启丢任务；`api.Deps` 已预留扩展位
2. **Milvus 历史案例召回** —— 成功修复的 diff 作为案例库，新任务先召回相似案例再动手
3. **鉴权与限流** —— API Key + 每仓库并发上限
4. **Linux/macOS 适配** —— 路径与命令白名单的平台差异

---

## License

MIT
