# codebug —— 自动改 bug 的 Go Agent

模块 `github.com/liu/codebug`，Go 1.26.4，工作区 `D:/code/go_agent/code_review`。
简历项目：gin 服务端为主体，MCP Server 与 CLI 共用同一套 agent 内核。
技术栈：gin + eino(ADK) + gorm/MySQL + Redis + RabbitMQ + Milvus（REST）+ 本地 Ollama bge-m3。
**只支持 Windows**（用户明确：先只做 Windows 平台），因此也没有 Dockerfile——
容器跑的是 Linux 用户态，而 `run_cmd` 只会调 `cmd.exe`。
Git 仓库已初始化（2026-11-27 首个提交 `feat: Redis 分布式锁 + Pub/Sub 替换进程内 Hub`），
`.gitattributes` 统一 LF——避免 Windows 检出成 CRLF 后 `edit_file` 匹配失败。

## 不可推翻的架构铁律

1. `go build → vet → test` 全绿才算修好，模型自述一律不算数。
2. 全程在 detached `git worktree` 里改，主工作区零污染，失败删目录。
3. 工具层默认拒绝写 `*_test.go`（防作弊），`run_cmd` 走白名单 + 拒绝 shell 元字符。
4. eino 用 ADK `adk.NewChatModelAgent`，**不用** `flow/agent/react`（官方已弃用）。
5. 代码检索用 regex + glob，不上向量；milvus 的定位是「历史修复案例召回」。
6. 模型通道：OpenAI 兼容协议，`OpenAI ChatModelConfig`。密钥只走环境变量，不落仓库。
7. **多实例只认 Redis**：事件总线是 `broker.Bus` 接口（Pub/Sub），仓库锁是
   `lock.Locker`（SET NX PX + Lua 比较删除 + 看门狗续约）。没配 `REDIS_ADDR`
   自动退化为进程内实现，但**必须打日志**——静默降级会让人排查一整晚。
8. 密钥只进 `.env`（已在 `.gitignore`），不进代码、文档、提交、日志。
9. **任务派发只走队列**：`internal/api` 里禁止再出现 `go runTask(...)` 这类直接起协程执行；
   执行逻辑只在 `internal/runner`，由 `queue.Queue` 驱动。
10. **鉴权必须排在限流之前**（gin 中间件顺序不能换）：反过来未认证请求也能消耗配额，
    攻击者不带密钥就能把合法调用方的桶打空。密钥只以 sha256 摘要形式出现在日志与 Redis key 里。

## 已完成模块

```
cmd/{cr,mcp,server,worker}   四个入口（都支持 .env 自动加载）
internal/app                 组件装配，server 与 worker 共用
internal/agent               eino ADK 组装、prompt、Fix 闭环、OnEvent 回调
internal/tools               5 工具(list_dir/read_file/search/edit_file/run_cmd) + guard
internal/verify              build→vet→test，失败输出压缩
internal/workspace           worktree 生命周期 + diff(过滤二进制)
internal/store               接口 + gorm/MySQL + 内存双实现 + 真库集成测试
internal/runner              执行层：Fixer（锁+召回+引擎+存案例，三入口共用）+ Handle（队列消费）
internal/cancel              取消信号接口 + Redis 实现 + 进程内降级
internal/queue               任务队列接口 + RabbitMQ + 进程内降级
internal/auth                API Key 解析 + 常量时间比对（不存明文）
internal/ratelimit           令牌桶限流：Redis Lua 共享 / 进程内降级
internal/cases               历史案例库：哈希向量 + Milvus REST + 空实现
internal/api                 gin 路由、SSE 推流、任务投递、鉴权与限流中间件
internal/broker              事件总线接口 + Redis Pub/Sub + 进程内降级
internal/lock                分布式锁接口 + Redis 实现 + 进程内降级
internal/mcpserver           官方 MCP Go SDK v1.8.0，fix_bug/verify_repo
migrations/001_init.sql      task / task_step
migrations/002_task_caller.sql  给 task 加 api_key 列 + (api_key,status) 索引
migrations/003_task_kind.sql    给 task 加 kind 列（fix / verify）
.github/workflows/ci.yml     CI：windows-latest，gofmt→build→vet→test；lint 单独 job 暂不阻塞
docker-compose.yml           redis + mysql + rabbitmq + milvus(+etcd+minio)
README.md                    架构图(mermaid) + 表说明 + 实测数据 + 已知限制
```


## 存储层：已从 database/sql 迁移到 gorm（2026-11-27）

用户明确要求技术栈含 gorm，故把 `internal/store/mysql.go` 从手写 SQL 重写为 gorm。
保持 `Store` 接口不变，内存实现未动。两个 DSN 坑在 `normalizeDSN` 里显式处理：

- `ParseTime = true`：否则 DATETIME 扫不进 `time.Time`。
- `ClientFoundRows = true`：MySQL 默认让 UPDATE 的 affected_rows 返回「真正改变的行数」，
  值没变时为 0，会被 `RowsAffected == 0 → ErrNotFound` 误判成记录不存在。
- `UpdateTask` 用 `Select(字段列表)`，否则 gorm 的 Updates(struct) 会跳过零值，
  永远清不掉 error / diff。
- 表名用 `TableName()` 钉死为 `task` / `task_step`，**不用 AutoMigrate**：
  建表语句由 migrations/001_init.sql 显式定义，要能被 review。


## 二期 Redis 化（本轮完成）的关键设计

- **事件信封**：Redis 只能发字节，用 `{type:"event"|"done"}` 区分「一条事件」和「任务结束」。
- **SSE 三层兜底**（顺序不能换）：先订阅 → 再回放落库步骤 → 定时回查状态。
  因为 Pub/Sub 不保存历史，订阅晚于 Finish 就永远等不到 done，靠状态回查收尾。
  回放用游标只补增量；`done` 只发一次（任务自己发的 done 与总线关闭会撞车）。
- **锁的正确性三点**：带 TTL（防死锁）、Lua 比较删除（防删别人的锁）、
  看门狗按 TTL/3 续约（一次修复动辄一分钟，固定 TTL 必翻车）。
- **锁丢失 → 取消任务**：互斥前提没了就停手，不硬着头皮继续改文件。
- **加锁顺序**：仓库锁 → 并发闸门 → 跑 agent。反过来会让排队任务白占 worker 槽位。

## 三期 RabbitMQ 化（本轮完成）的关键设计

- **API 与执行层拆开**：`api` 只落库+投递，`runner` 只消费+执行，`cmd/worker` 是纯执行入口。
  `cmd/server` 默认也消费（`WORKER=false` 可关），单机开发不用起两个进程。
- **并发闸门搬家**：从进程内 `chan struct{}` 信号量改成 broker 的 `prefetch`。
  信号量只约束单进程，prefetch 随实例数自然放大。
- **队列三件套**：quorum 队列（Raft 持久化）+ `x-delivery-limit=3`（毒丸消息三次后进死信）
  + `prefetch`。死信队列名自动为 `<队列名>.dlq`，交换机 `<队列名>.dlx`。
- **幂等靠终态检查**：`runner.Handle` 第一件事查任务状态，终态就跳过并 ack。
  消息重投无法避免（ack 丢失 / 进程被 kill），去重表不如查一次库。
- **进程退出时 `Nack(requeue=true)`**，不把任务判 failed——它没做错什么。
  万一其实已跑完，重投会被终态检查挡掉。
- **失败分两类**：handler 返回 error = 基础设施失败 → 进死信；
  任务本身没修好 → 写 store，handler 返回 nil → ack。

## 四期 鉴权与限流（本轮完成）的关键设计

- **密钥存储**：`API_KEYS="name:secret[:rpm[:task_rpm]],..."`，解析后立刻丢掉明文，
  只留 sha256 摘要（`Key.ID` 取前 8 位）。`Key` 结构体里根本没有 Secret 字段，
  所以不可能被日志打印出来。
- **常量时间比较**：先各自 sha256 再 `subtle.ConstantTimeCompare`，
  且遍历全部候选不提前 return（否则「第几个 key 匹配」会通过耗时泄漏）。
- **两个桶**：`api`（通用读）与 `task`（POST /tasks）分开计数。
  提交任务要编译整个仓库，和读接口不是一个量级，共用一个桶会让前端轮询把提交额度吃光。
- **令牌桶用 Lua**：读令牌/算补充/扣减/写回必须原子，否则并发下双双放行。
  时间戳由 Go 传入而非脚本取 Redis TIME——这样单测能用 miniredis 跑，
  代价是依赖实例间时钟基本同步（对令牌桶只影响补充量小数位）。
- **fail open**：限流脚本报错时记日志并放行。Redis 抖一下就全 503 的代价更大。
- **`/healthz` 免鉴权**：探针拿不到密钥，要鉴权等于把服务探成下线。

## 待办（按简历价值排序）

1. **案例库治理**（未开始）：只增不删，也没有「案例修错了要下架」的机制。
2. **向量写入异步化**（未开始）：现在存在任务收尾路径上，案例多了会拖慢收尾。
3. **密钥轮换**（未开始）：支持双密钥过渡，避免换 key 就得重启。
4. **孤儿 worktree 清理**（未开始）：worker 被 kill 会留下 worktree，
   可在启动时对本仓库 `git worktree prune`。
5. **golangci-lint 转阻塞**（未开始）：配置还没在本地验证过，见「环境坑」。
6. **Linux/macOS 适配**（未开始）：只按 Windows 调过；跨平台之后才谈得上 Dockerfile。
7. **请求日志 / Request-ID / metrics**（未开始）：现在只有 gin 默认的 debug 输出，
   多实例下排查一次跨实例请求要靠 `INSTANCE_ID` 手工对日志。

## 五期 并发上限 + 案例召回（本轮完成）

**并发上限（按调用方）**
- 计数口径：库里数 `status IN (pending, running)` 且 `api_key = caller`。
  任务一终态计数自动降，不需要显式减计数（Redis 计数器在 worker 被 kill 时会泄漏）。
- 「查计数 + 建任务」不原子，用一把短命分布式锁（`admit:<callerID>`，TTL 5s）包住；
  拿不到锁时 fail open 并告警。
- 与限流是两个约束：限流管入口速度，这个管同时在跑的量。
- 迁移 `002_task_caller.sql` 已手动应用过（Docker 初始化只在首次建库时跑脚本）。

**案例召回（Milvus + 本地 bge-m3）**
- **不引 gRPC SDK**，直接打 REST（`http://127.0.0.1:19530/v2/vectordb/...`）。
  依赖面从十几个模块降到零，也绕开了模块缓存损坏。
- **向量模型用本地 Ollama 的 bge-m3**（1024 维，宿主机跑，不在 compose 里）。
  用本地而不是云：问题描述里带内部代码和报错栈，不该发出去。
  没有 Ollama 时 `EMBEDDER=hashing` 用字符 n-gram 兜底。
- `Embedder` 接口带 ctx 和 error：接上真模型后网络会失败，
  早期签名 `Embed(text) []float32` 只能返回零向量，会让召回静默失效。
- **维度启动时实测**，不写死 1024；`checkDim` 校验已有集合的维度，
  换 embedder 时启动即报「请删集合或换 CASE_COLLECTION」。
- **阈值属于 embedder**（`DefaultThreshold()`）：哈希 0.25，bge-m3 0.62。
  实测 bge-m3 下相似 0.733、无关 0.443，阈值卡在中间。
- 集合结构扁平：一条案例一行（id/repo/problem/summary/diff/steps/elapsed_ms/created_at/vector）。
  HNSW 索引而不是 IVF——案例量级小，IVF 聚类在样本少时召回很差。
- 检索用 `consistencyLevel: Strong`：刚写完的案例下一次就要能召回。
- 只存成功的修复（失败案例的「结论」本身就是错的）。
- **Milvus 挂了只关掉召回，不退出**——这是唯一一个「挂了也能照常干活」的组件。
- `hint` 事件既推流也落库（seq=0），否则客户端连得晚就永远看不到。



## 六期 统一执行入口 + 取消 + verify 异步（本轮完成）

**统一执行入口（runner.Fixer）**
- 之前 MCP 与 CLI 直接调 `engine.Fix`，只有队列那条路有仓库锁和案例召回。
  同一个仓库被编辑器里的 MCP 调用和后台 worker 同时改，只差一次巧合。
- `runner.Fixer` 收口「抢锁 → 召回 → 跑引擎 → 存案例」，`Request` 里**不带 store/bus**
  （任务记录与事件推流是 HTTP 才有的概念），三个入口才真正共用一套逻辑。
- `Fixer.engine` 是接口（`Engine`），不是 `*agent.Engine`：这样整条链路能在测试里
  跑完整（锁真的抢、提示真的注入、案例真的入库），不必调模型。
- 构造函数显式判空再转接口——`*agent.Engine` 的 nil 装进接口会变成「非 nil 接口」，
  后面 `f.engine == nil` 永远不成立，nil 指针照样被调用。
- `app.BuildKernel` 是 CLI/MCP 的最小装配（引擎 + 锁 + 案例库），
  连不上 Redis 只降级不退出：短命进程里「进程内锁」本就没意义，但不该因此跑不起来。
- CLI 的进度写 stderr，stdout 留给结论和 diff（`cr fix ... > patch.diff` 才可用）。
- 顺带改了语义：任务状态在**抢锁之前**就置 running。worker 接手即在跑，只是在排队等锁。

**取消（internal/cancel）**
- `store.StatusCanceled` 从二期就定义，但从没有任何代码写入它——状态机里挂着个死状态。
- 光改库不够：任务可能跑在别的实例上，那个实例不轮询数据库。
  所以取消 = 改库（拦排队中的）+ 发信号（叫停正在跑的）。
- Redis 实现用**一个 key 兼作频道名**：`PUBLISH` 叫醒在跑的（延迟最低），
  `SET` 留存 24h 让排队中被取出来时也能看到。只广播会丢排队窗口，只写 key 要等轮询。
- **Watch 的顺序是先 SUBSCRIBE 再查标记**。反过来会漏掉「查完标记→信号发出→订阅生效」
  这段窗口，而且漏得静默：任务照常跑完，用户以为取消没生效。
- 取消**不记 failed**：取消不是失败，混进失败率会让统计和排查都变味。
  信号与完成擦肩而过时按结果落库（宁可状态从 canceled 翻回 succeeded）。
- API 顺序：先改库再发信号。反过来，跑任务那边收到信号去查库可能还是 running，
  于是把自己的状态写回去，取消白点。
- 已 canceled 幂等 200；已 succeeded/failed 返回 409。

**verify 异步化**
- `/verify` 原本同步跑，最长 300 秒压在 API 实例上——和「API 轻量、执行交给 worker」
  矛盾，纯 API 实例（`WORKER=false`）根本不该有执行能力。
- 任务表加 `kind`（fix/verify），`/verify` 落库+投递返回 202，runner 按 kind 分支。
- verify 不建 worktree、不改文件，**不抢仓库锁**；结果包成 `agent.Report` 复用同一段
  终态落库逻辑（两条路径各写一遍，迟早出现「一种任务忘了写 stage」）。
- 顺手删掉 API 层的 `*agent.Engine`：最后一项同步执行搬走后，这层一行执行代码都没有。

## 运行方式

```bash
docker compose up -d          # redis + mysql + rabbitmq + milvus(etcd/minio)
# .env 里放 OPENAI_* / REDIS_ADDR / MYSQL_DSN / RABBITMQ_URL / API_KEYS / MILVUS_ADDR
./bin/cr.exe fix -repo <路径> -problem "<报错>"
./bin/server.exe              # :8787，默认同进程也消费队列
./bin/worker.exe              # 纯执行层，可起多个
./bin/codebug-mcp.exe         # stdio，挂 Cursor / Claude Code
```

纯 API 实例：`HTTP_ADDR=:8787 INSTANCE_ID=A WORKER=false ./bin/server.exe`。
调接口必须带 `Authorization: Bearer <key>`（`/healthz` 除外）。
`GET /healthz` 直接暴露 `bus` / `lock` / `queue` / `ratelimit` / `auth`，漏配一眼可见。


集成测试（未设环境变量自动跳过，保证没装中间件的机器 `go test ./...` 也全绿）：

```powershell
$env:REDIS_ADDR="127.0.0.1:6379"
go test ./internal/broker/ ./internal/lock/ -run Integration -v
$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
go test ./internal/store/ -run MySQL -v
$env:RABBITMQ_URL="amqp://codebug:codebug123@127.0.0.1:5672/"
go test ./internal/queue/ -run Integration -v
```

store 集成测试用独立库 `codebug_test`，并每次重放 `migrations/001_init.sql`——
这样建表脚本本身也被验证，不会悄悄过期。

## 实测数据（可写简历）

单实例：7 轮完成修复；CLI 48.1s / 63.3s，HTTP+SSE 36.6s；补丁 2 行。

本轮（Docker Redis + MySQL + RabbitMQ）：

| 场景 | 结果 |
|---|---|
| 跨实例 SSE：任务提交给 A，SSE 连 B | 23.9s 收到 17 条事件（database/sql 版）；gorm 版 20.8s / 18 条事件，succeeded，6 轮，diff 2 行 |
| 仓库锁：同一仓库并发提交到 A 与 B | B 排队 23.98s 拿到锁；两任务串行 46.7s（并行会 ~22s） |
| 看门狗续约 | TTL=1s，持有 2.5s 后锁仍被持有，剩余 TTL 826ms |
| MySQL 真库 | task/task_step 建表成功，18 条步骤正常落库；`/stats` 返回 avg_steps=6、avg_elapsed_ms=20572 |
| API/Worker 拆分 | 提交给 `WORKER=false` 的 A，由独立 `worker.exe` 执行；A 零执行，SSE 仍收 18 条事件，21.1s 完成 |
| Worker 中途被 kill | 心跳超时后消息重投（`重投=true`），任务最终 succeeded、队列清空；同一条 SSE 跨越崩溃与重启 |
| 鉴权 | 无密钥/错密钥 → 401 + `WWW-Authenticate`；Bearer 与 X-API-Key 都通；`/healthz` 免鉴权；SSE 也要求密钥 |
| 限流（task_rpm=2） | 连提 3 次 → 202/202/429，`Retry-After: 30`、`retry_after_ms: 29724` |
| 限流隔离 | 提交桶打满后 GET 仍 200；另一个 key 照常 202（不连坐） |
| 并发上限（max_inflight=1） | 任务在跑时再提 → 429 `{"error":"该调用方在跑的任务数已达上限","inflight":1,"max":1}` |
| 案例召回 | 哈希向量：1 条时召回 1 条（0.471）；bge-m3：字面几乎不重合也召回（0.689） |
| 语义 vs 词面 | 同一对文本：哈希 0.361 / bge-m3 0.733；bge-m3 无关问题 0.443，阈值 0.62 |
| 案例可见性 | SSE 出现 `hint` 事件（恰好一次）；`/tasks/:id/steps` 第一条 `seq=0 kind=hint` |
| 维度校验 | 512 维集合 + 256 维 embedder → 启动即报「请删除该集合或改用其它 CASE_COLLECTION」 |
| 密钥不外泄 | Redis 桶名只有摘要（`codebug:rl:task:a0fccb0d`），仓库与日志无明文 |
| 取消 | 任务跑起来 10s 后点取消 → 同一秒内 worker 收到信号中止，状态停在 canceled（`error=调用方取消`），未误判为 failed；`/healthz.cancel=redis` |
| /verify 异步化 | HTTP 302ms 返回 202（`kind=verify`），worker 33.1s 跑完 succeeded；同步版要占住连接 30s+ |
| MCP/CLI 共用内核 | `cr verify -repo .` 启动日志出现「仓库锁走 Redis SET NX PX」「已连接 Milvus」——和 worker 抢同一把锁 |

Fixture：`D:/tmp-codebug-fixture`（折扣边界 `>` 应为 `>=`，测完仍保留 bug 供复跑）。

## 环境坑（避免重复踩）

- 本机 3306/6379 原是 WSL 端口转发且 `wsl.exe` 被安全策略禁用 → **已改用 Docker**，
  `docker-compose.yml` 一把起齐，镜像本地都有缓存。
- **RabbitMQ 心跳 10s 才会判定连接死亡**：kill 掉消费者后，未 ack 消息要等约 10s
  才回到 ready。演示「重投」时别只等 3s 就下结论。
- 被杀 worker 的仓库锁要等 TTL 过期才释放（默认 90s），重投的任务会排队。
  演示时可临时设 `REPO_LOCK_TTL_SEC=15`，否则要等一分半。
- DSH 沙箱曾报 `grantWrite` 失败（workspace ACL 缺 WRITE_OWNER），
  用 `diagnose-windows-sandbox-acl` 脚本修好；备份在 `D:/code/go_agent/acl-recovery/`。
- `go mod tidy` 会因 segmentio 测试依赖报错，新增依赖请逐个 `go get <pkg>`。
- **模块缓存会解压出空目录**（segmentio 那次、milvus SDK 这次都是）。
  症状：`go build` 报 `missing go.sum entry` 或 `cannot find module providing package`。
  处理：删掉 `D:/Cache/go-mod/<module>@<ver>` 目录后 `go mod download <module>` 重新解压。
- Milvus 的 `collections/get_stats` 返回 `rowCount=0` 是正常的——它只统计已 seal 的段，
  刚插入的数据在 growing segment 里。要确认条数就用 search 或 query。
- **本地向量模型在宿主机 Ollama**：`ollama serve` + `ollama pull bge-m3`（1.2GB）。
  没起 Ollama 时 `EMBEDDER=ollama` 会让案例召回降级为关闭（日志有明确提示）。
  换 embedder 后旧集合维度不兼容，删集合或换 `CASE_COLLECTION`。
- `D:/Cache/go-mod` 里 `segmentio/asm@v1.2.1` 曾是残缺副本，处理方式见 2026-11-27.md。
- MCP stdio 模式下 stdout 被协议独占，日志必须走 stderr。
- **`go install golangci-lint@latest` 在这个环境装不上**：模块解析会把传递依赖拉到
  不兼容的版本（`gobwas/glob@v1.1.0` 没有 `syntax/ast`、`protobuf@v1.36.12` 没有
  `internal/encoding/messageset`），换 `@v1.64.8` 也一样。所以 CI 里的 lint 只能
  用 `golangci-lint-action`（下的是预编译二进制，不走 go install），且暂时不阻塞。
- 新增迁移要手动执行：Docker 只在**首次建库**时跑 `migrations/`。
  `docker exec -i codebug-mysql mysql -uroot -p<pwd> codebug < migrations/003_task_kind.sql`
  （003 已应用，`DESC task` 里能看到 `kind varchar(16) NOT NULL DEFAULT 'fix'`）。

## 已知限制（写简历时如实说明，别包装成分布式）

- 实时事件在订阅者积压时会被丢弃（刻意取舍：不阻塞 agent）；客户端重连可拿全量历史。
- Pub/Sub 不保存历史，`done` 可能丢失，靠 SSE 定时回查状态兜底（默认 10s）。
- Worker 被 kill 会留下孤儿 worktree（重投任务会新建一个，旧的需 `git worktree prune`）。
- 没有延迟重试：任务失败直接进死信，不做退避（需 delayed-message-exchange 插件）。
- 消息重投会让同一条 SSE 收到两轮事件、seq 重复，靠客户端去重。
- 鉴权只有 API Key：没有 OAuth/JWT/签名，也没有密钥轮换与过期，换 key 要重启。
- 案例库只增不删，没有下架机制，也没有容量上限。
- 向量模型依赖宿主机 Ollama（不在 compose 里，避免重复下载 1.2GB）；
  没起来时案例召回降级为关闭。
- bge-m3 在 CPU 上跑，几百字文本几百毫秒；案例多了写入会成为瓶颈。
- 并发配额是软上限：拿不到分布式锁时放行（fail open），极端情况下会短暂超出。
- 没配 Redis 时限流按实例数放大，并发配额的锁也只在本进程内有效。
- 锁丢失会中止任务，但已写入 worktree 的改动不会自动回滚（worktree 会被删除，主仓库无污染）。
- 没配 Redis 时取消信号只在本实例内有效：多实例下用户点了取消、任务跑在别的实例上，
  这次取消会静默失效（`/healthz.cancel=local` 就是这个信号）。
- 取消与完成擦肩而过时按结果落库，状态可能从 canceled 翻回 succeeded。
- golangci-lint 还没进阻塞门禁（CI 里 `continue-on-error`），配置未在本地验证过。
- 只支持 Windows，因此没有 Dockerfile。

