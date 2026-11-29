# codebug —— 自动改 bug 的 Go Agent

模块 `github.com/liu/codebug`，Go 1.26.4，工作区 `D:/code/go_agent/code_review`。
gin 服务端为主体，MCP Server 与 CLI 共用同一套 agent 内核（简历项目）。
栈：gin + eino(ADK) + gorm/MySQL + Redis + RabbitMQ + Milvus(REST) + 本地 Ollama bge-m3。
**只支持 Windows**（`run_cmd` 只调 `cmd.exe`），故无 Dockerfile。
`.gitattributes` 统一 LF——Windows 检出成 CRLF 会让 `edit_file` 匹配失败。

## 架构铁律

1. `build → vet → test` 全绿才算修好，模型自述一律不算数。
2. 只在 detached `git worktree` 里改，主工作区零污染，失败删目录。
3. 工具层拒绝写 `*_test.go`（防作弊）；`run_cmd` 白名单 + 拒绝 shell 元字符。
4. eino 用 `adk.NewChatModelAgent`，不用已弃用的 `flow/agent/react`。
5. 代码检索用 regex + glob 不上向量；milvus 只负责「历史案例召回」。
6. 模型密钥/调用方密钥只走环境变量；连接串可写本地 `config.yaml`（该文件 gitignore，仓库只留 example）。
7. 多实例只认 Redis（`broker.Bus` / `coord.Locker`），降级必须打日志。
8. 任务派发只走队列，`internal/api` 禁止 `go runTask(...)`。
9. 鉴权必须排在限流之前（否则未认证请求也能消耗配额）。

## 结构

`cmd/{cr,mcp,server,worker,eval}`；`internal/` 17 包：app agent tools verify workspace store runner
queue auth ratelimit cases obs api broker coord mcpserver config。
`migrations/001~004`；`eval/cases/`（5 个带测试的已知 bug）；`.github/workflows/ci.yml`（windows-latest）；
`docs/{api,operations,development,structure,data-model}.md` + CHANGELOG。

## 关键设计与踩过的坑

**包整理（十四期）**：`lock` + `cancel` → `internal/coord`（`Locker/LocalLocker/RedisLocker`、
`Signal/LocalSignal/RedisSignal`）；`logging` + `trace` + `metrics` → `internal/obs`
（`Setup/Continue/Start/NewRegistry`）。合并理由：两组各自共享同一份约定（降级日志怎么写 /
同一个 ctx 装配一次）。`broker` 与 `queue` 故意不合（广播可丢 vs 必须 ack）。
逐文件职责与依赖方向在 `docs/structure.md`，数据结构与状态机在 `docs/data-model.md`。

**存储（gorm）**：`normalizeDSN` 必须 `ParseTime` + `ClientFoundRows`（后者否则 UPDATE 未变更时
RowsAffected=0 被误判 ErrNotFound）；`UpdateTask` 用 `Select(字段)`（否则 Updates(struct) 跳过零值，
清不掉 error/diff）；不用 AutoMigrate，建表归 migrations/。

**Redis（二期）**：事件信封 `{type: event|done}`；SSE 三层兜底「先订阅 → 回放落库 → 定时回查状态」
（Pub/Sub 不存历史）；锁 = TTL + Lua 比较删除 + 看门狗 TTL/3 续约；锁丢失即取消任务；
加锁顺序「仓库锁 → 并发闸门 → 跑 agent」（反过来排队任务白占槽位）。

**RabbitMQ（三期）**：api 只落库+投递，runner 只消费执行，`cmd/worker` 纯执行；
并发闸门从 `chan` 信号量改为 `prefetch`（随实例数放大）；quorum 队列 + `x-delivery-limit=3` → `.dlq`
+ prefetch；幂等靠 `runner.Handle` 查终态；进程退出 `Nack(requeue)` 不判 failed；
失败分两类：handler error = 基础设施失败 → 死信；任务没修好 → 写库 + ack。
**发布通道自愈**：`publisher()` 在 `pub == nil` 时重建；`Publish` 失败重试一次；
`watchClose` 靠 `NotifyClose` + 指针比较清空（主动关闭一律先置 nil 再 Close）；
`dropPublisher(ch)` 只关自己那一条。三条规则合起来才做到「一次故障只重建一条连接」。
**发布确认**：通道 `Confirm(false)` + `PublishWithDeferredConfirm` + `WaitContext`（5s 独立超时，
请求 ctx 未必有 deadline）；`dc == nil` 必须当失败（未开 confirm 时它返回 nil 而不报错）；
确认超时不再重发（消息可能已入队，重复由终态检查吃掉）。实测代价 0.44ms → 9.17ms/条。

**鉴权限流（四期/八期）**：`API_KEYS="name:secret[:rpm[:task_rpm]]"`，解析后只留 sha256，
`Key` 无 Secret 字段；标识用 `Name` 不用 digest（换 key 不重置桶）；同名多密钥 = 轮换；
常量时间比较且遍历全部候选不提前 return；两个桶 api / task；Lua 令牌桶，时间戳由 Go 传入
（可 miniredis 测）；脚本报错 fail open；`/healthz` 免鉴权。

**并发上限 + 案例召回（五期/九期）**：计数口径 = 库里 `pending+running` 且 `api_key=caller`，
「查+建」用短命锁 `admit:<caller>` 包住；Milvus 走 REST 不引 gRPC SDK；embedder 用本地 bge-m3
（问题带内部代码不该外发），无 Ollama 时 `EMBEDDER=hashing`；维度启动实测 + `checkDim`；
阈值属于 embedder（hash 0.25 / bge 0.62）；HNSW 不用 IVF；`consistencyLevel=Strong`；只存成功案例；
Milvus 挂了只关召回不退出；`cases.Async` 只把 Add 异步化（召回必须同步），队列满丢新的，
`Close` 先排空——`os.Exit` 不跑 defer，CLI/MCP 已改成显式关闭。

**runner.Fixer（六期）**：三入口收口「抢锁 → 召回 → 跑引擎 → 存案例」，`Request` 不带 store/bus；
`Fixer.engine` 是接口，测试可不调模型跑全链路；构造时显式判空（`*agent.Engine` 的 nil 装进接口
≠ nil 接口）；CLI 进度写 stderr，stdout 留结论与 diff。

**取消（六期）**：取消 = 改库（拦排队）+ 发信号（叫停运行）；Redis 一个 key 兼作频道名
（PUBLISH 叫醒 + SET 留存 24h）；`Watch` 先 SUBSCRIBE 再查标记（反了会静默漏取消）；
取消不记 failed；先改库再发信号；已 canceled 幂等 200，终态 409。

**verify 异步（六期）**：`/verify` 落库+投递 202，`task.kind` 区分；verify 不建 worktree 不抢锁；
结果包成 `agent.Report` 复用终态落库。

**可观测性（七期/十一期）**：Request-ID 沿用或生成并回写；访问日志在最外层（401/429/404 也记）；
手写 Prometheus 文本导出不引 client_golang；标签用 gin `FullPath` 模板、404 归 `unmatched`；
耗时按 (方法, 路由) 聚合、状态码只进计数（重复标签组合会让抓取端**整批**报错）；标签按 key 排序归一化；
`formatValue` 的 `_sum` 固定六位小数；指标注册表抽到 `internal/metrics` 供 worker 复用
（`WORKER_METRICS_ADDR`，默认不开，bind 失败只告警）；slog JSON + ctxHandler 注入
trace_id/span_id/request_id，`WithAttrs` 必须转发；`log.Printf` 桥接进 slog；
手写 W3C traceparent：HTTP 只 `Continue`，任务执行才 `Start`，经 `queue.Job.TraceParent` 传播。

**验收强度与成本（十二期）**：`verify` 改 `go test -json` 统计真实用例数，`tests_run=0`
表示仓库没测试（只是编译级通过）；`engine.judge` 在 verify 之后按「预算 → 失败 → 无测试 →
改动规模」顺序改判，stage 变为 `budget`/`notests`/`scope`，都不再计成功；token 从
`msg.ResponseMeta.Usage` 累计，成本存整数微元（token × 元/百万 = 微元，不用除）；
`cmd/eval` 每个用例复制到临时目录再 `git init`，且**不传 CaseID**（否则第二次评估会
召回自己的答案，测的是缓存不是能力）。改动统计里**二进制不计入 `Files`**——
`go build ./...` 会在工作区留下可执行文件，算进「改了几个文件」会让守卫变成随机数
（实测把一次两行的正确修复算成 2 个文件）。

**治理（七期）**：`workspace.Sweep` 按「目录年龄 >1h」判遗留，先读 `.git` 反查仓库再删；
案例 `DELETE` + `CASE_RETENTION_DAYS`（每 6h 清）；Milvus `deleteCount` 不能当存在性判断
（逻辑删除会重复匹配），先 query 再删。

**案例容量上限（十三期）**：`cases.Store.Trim(max)` 把总数压到 max 以内、删最旧的；
实现是「query 全量 id+created_at（limit 16384）→ 本地按时间升序（同秒用 id 兜底）
→ 每 200 条一批 `id in [...]` 删」，返回值用**提交删除条数**而不是 `deleteCount`；
`CaseMaxCount` 默认 5000，与保留期是「或」关系、两个维度互不阻塞；
`Async` 必须同步透传（调用方要靠返回值写日志）。真机验证：6 条压到 2 条 → 删最旧 4 条。

## 实测数据（简历可用）

- 单次修复 6~7 轮：CLI 48.1s / 63.3s，HTTP+SSE 36.6s，补丁 2 行。
- 跨实例 SSE（提交给 A、订阅 B）：20.8s 收 18 条事件。
- 仓库锁：同一仓库并发提交 A 与 B，B 排队 23.98s 拿锁，两任务串行 46.7s。
- worker 被 kill：心跳超时（~10s）后消息重投，任务仍 succeeded，同一条 SSE 跨崩溃。
- 限流 task_rpm=2 → 202/202/429 + `Retry-After`；提交桶打满后 GET 仍 200。
- 并发上限 max_inflight=1 → 429 带 `inflight`/`max`。
- 语义召回：bge-m3 相似 0.733 / 无关 0.443，阈值 0.62。
- 取消：跑 10s 后取消，同一秒 worker 中止，状态 canceled 不误判 failed。
- `/verify` 302ms 返回 202（同步版要占连接 30s+）。
- 跨进程追踪：API 与 worker 的 `trace_id` 一致，`parent_span_id` 指回 API 段。
- 评估集（5 个带测试的已知 bug）：**5/5 通过**，平均 6 轮 / 49.6s / 13.2k tokens，
  每个用例都真跑满 2 条断言，补丁均 1 文件 2~5 行。
- 端到端（MySQL + Redis + RabbitMQ + Ollama，Milvus 未起）：fixture 修复 6 轮 / 31.5s /
  12.9k tokens，落库 `tests_run=1`、`changed_files=1`、`changed_lines=4`、`cost_micros=0`。

## 环境坑

- 配置在 `config/config.yaml`（本地实配，含连接密码，已 gitignore；**已从项目根挪进 `config/` 子目录**，
  同目录还有 `config_example.yaml`）；`.env` 只剩模型密钥与调用方密钥。
  默认查找顺序「当前目录 → 上一级」，测试里用 `t.Chdir(t.TempDir())` 隔离。

- 本机 3306/6379 被 WSL 的 `wslrelay` 占着（绑 `127.0.0.1`，比 Docker 的 `0.0.0.0` 更具体），
  所以 `127.0.0.1:端口` 连到的是 WSL 那个实例。compose 保持**默认端口**，
  `.env` 里改用 IPv6 回环连容器：`tcp([::1]:3306)`、`REDIS_ADDR=[::1]:6379`
  （Docker 绑 `[::]`，WSL 只占 IPv4 的 127.0.0.1）。
  症状极具迷惑性：容器 healthy、密码也对，却报 Access denied / NOAUTH。
- RabbitMQ 心跳 10s 才判死；被杀 worker 的锁要等 TTL（演示设 `REPO_LOCK_TTL_SEC=15`）。
- 模块缓存会解压出空目录 → 删 `D:/Cache/go-mod/<mod>@<ver>` 再 `go mod download`。
- `go mod tidy` 会因 segmentio 测试依赖报错，新增依赖逐个 `go get`。
- Milvus `collections/get_stats` 的 `rowCount=0` 正常（只统计 sealed segment）。
- Ollama 未起 → 案例召回降级关闭；换 embedder 要删集合或改 `CASE_COLLECTION`。
- MCP stdio 下 stdout 被协议独占，日志必须走 stderr。
- 9091 被 compose 的 Milvus 占用，worker 指标用 `:19091`。
- `go install golangci-lint` 在此环境装不上（传递依赖不兼容），CI 用 action 且暂不阻塞。
- 新增迁移要手动执行（Docker 只首次建库跑 `migrations/`）。
- **`go build -o <dir> ./...` 对纯库模块会报 `no main packages to build`**——
  这个坑在 verify 里埋了很久，直到跑评估用例才暴露（用例都是库包）。
  build 阶段现在用普通 `go build ./...`，二进制产物由 diff 的过滤兜住。

## 待办

1. 密钥热加载（轮换已不停机，但每步要重启；Windows 无 SIGHUP → 走管理接口）。
2. golangci-lint 转阻塞。
3. OTel（可选：要采样/瀑布图时再换 SDK）。
4. Linux/macOS 适配（之后才谈得上 Dockerfile）。

## 已知限制（如实说，不包装成分布式）

- Pub/Sub 不存历史：积压会丢事件、`done` 可能丢（靠 10s 状态回查）；重投会让 seq 重复，客户端去重。
- 无延迟重试，失败直接进死信。
- 鉴权只有 API Key，无 OAuth/JWT/签名；换 key 要重启。
- 并发配额是软上限（fail open 会短暂超出）；没 Redis 时按实例数放大。
- 锁丢失会中止任务，但不回滚已写入 worktree 的改动（worktree 删除，主仓库无污染）。
- 没 Redis 时取消只在本实例有效。
- 案例写入异步：队列 64、单 worker、满了丢新的，强杀会丢。
- 指标是每实例的；追踪只有 traceparent + span 日志，没有瀑布图与采样。
- 只支持 Windows，因此没有 Dockerfile。
- 成本默认不计价：`PRICE_*_PER_M=0` 时只记 token，`cost_micros` 恒为 0（不是免费）。
- 评估只有 5 个用例、串行跑；没有并发，也没有多次重复取方差的默认行为（要 `-repeat`）。
- 范围守卫是「事后判负」：补丁已经写进 worktree 才发现太大，白跑一轮；模型看不到实时反馈。
