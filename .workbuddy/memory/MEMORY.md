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
internal/auth                API Key 解析 + 常量时间比对（不存明文）+ 同名多密钥轮换
internal/ratelimit           令牌桶限流：Redis Lua 共享 / 进程内降级
internal/cases               历史案例库：哈希/bge-m3 向量 + Milvus REST + 空实现
                             + 下架（Delete）+ 保留期（DeleteBefore）+ 异步写（Async）
internal/metrics             指标注册表（Counter/Gauge/Summary）+ Prometheus 文本导出
internal/logging             slog 装配 + 自动注入 trace_id / span_id / request_id
internal/trace               W3C traceparent 解析注入 + span 记录（走 slog）
internal/api                 gin 路由、SSE 推流、任务投递、鉴权与限流中间件、
                             Request-ID / 访问日志 / 手写 /metrics
internal/workspace           worktree 生命周期 + diff + Sweep（清理被 kill 留下的）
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
  只留 sha256 摘要（`Key.digest`）。`Key` 结构体里根本没有 Secret 字段，
  所以不可能被日志打印出来。
- **标识用名字，不用摘要**（八期改的）：摘要会随密钥变，一旦换 key 限流桶和
  并发配额就重置；名字稳定，同名多密钥天然共用同一份额度，这才让轮换可用。
- **常量时间比较**：先各自 sha256 再 `subtle.ConstantTimeCompare`，
  且遍历全部候选不提前 return（否则「第几个 key 匹配」会通过耗时泄漏）。- **两个桶**：`api`（通用读）与 `task`（POST /tasks）分开计数。
  提交任务要编译整个仓库，和读接口不是一个量级，共用一个桶会让前端轮询把提交额度吃光。
- **令牌桶用 Lua**：读令牌/算补充/扣减/写回必须原子，否则并发下双双放行。
  时间戳由 Go 传入而非脚本取 Redis TIME——这样单测能用 miniredis 跑，
  代价是依赖实例间时钟基本同步（对令牌桶只影响补充量小数位）。
- **fail open**：限流脚本报错时记日志并放行。Redis 抖一下就全 503 的代价更大。
- **`/healthz` 免鉴权**：探针拿不到密钥，要鉴权等于把服务探成下线。

## 待办（按简历价值排序）

1. **密钥热加载**（未开始）：轮换已能不停机，但每一步还得重启；Windows 没有 SIGHUP，得走管理接口。
2. **golangci-lint 转阻塞**（未开始）：配置还没在本地验证过，见「环境坑」。
3. **接 OTel（可选）**（未开始）：需要采样/批量上报/瀑布图时，把 internal/trace 换成 SDK。
4. **案例容量上限**（未开始）：保留期只管「太老的」，不管「太多了」。
5. **Linux/macOS 适配**（未开始）：只按 Windows 调过；跨平台之后才谈得上 Dockerfile。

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

## 七期 可观测性 + 遗留清理 + 案例治理（本轮完成）

**可观测性（internal/api/metrics.go + observe.go）**
- Request-ID：`X-Request-ID` 有就沿用、没有就生成 8 位并回写。沿用是为了让前端
  上报的错误和后端日志对上。
- 访问日志放最外层（Recovery 之后、鉴权之前），所以 401/429/404 也记录——
  只记成功请求的话，「谁在被刷」永远查不出来。日志里 `caller=-` 就是未认证。
- `/metrics` 手写 Prometheus 文本格式，不引 client_golang（少十几个依赖，
  也不用接受它的全局注册表）。两个必须做对的地方：
  1. **标签用路由模板（gin FullPath），不是真实路径**。真实路径会让
     `/tasks/<每个 uuid>` 各生成一条时间序列；404 统一归 `unmatched` 桶。
  2. **耗时按 (方法, 路由) 聚合，状态码只留在计数里**。第一版把两者存同一个
     map（键里带 code），结果同路由 200+401 会出两行标签完全相同的 `_sum`/`_count`。
     Prometheus 文本格式不允许重复标签组合，抓取端会**整批报错**而不是丢一条。
     实测 /metrics 时发现的，已单独一个 fix 提交。
- `/healthz` 与 `/metrics` 自己不进日志也不计数，否则探针会淹掉真实请求。
- `store.Stats` 加了 `Inflight`（pending + running）：`Total` 只算已结束的任务，
  减不出「现在有多少活在跑」。

**遗留 worktree 清理（workspace.Sweep）**
- 判据用「目录年龄 > 1 小时」而不是「谁在持有」：Windows 上判断持有要遍历句柄表，
  代价远超收益；一次修复硬上限 30 分钟，1 小时门槛足够安全。
- 顺序必须「先读 .git 反查仓库，再删目录」——删完就再也读不到那个文件。
  worktree 里的 `.git` 是文件，内容 `gitdir: <repo>/.git/worktrees/<name>`。
- 挂在 `app.Build` 里（server 与 worker 都要做，漏一个就出现「跑久了建不了 worktree」）。

**案例治理**
- `DELETE /api/v1/cases/:id`：案例 ID 就是任务 ID。未启用案例库回 409（空实现删不掉
  东西，回 200 是撒谎），删不存在的回 404。
- 保留期 `CASE_RETENTION_DAYS`（默认 90，0=永不清理），runner 的 Serve 里每 6 小时一次。
- **真机的坑**：Milvus 删除是逻辑删除，`deleteCount` 是「匹配到的行数」，
  同一批行会被再次匹配——删第二次照样返回 1。第一版拿它当存在性判断，
  实测「重复下架」也报成功。现在先 query 确认存在再删，query 用 Strong 一致性。

## 八期 密钥轮换（本轮完成）

- 之前 `ParseKeys` 直接拒绝同名条目 → 「换 key 必须让所有客户端同一秒改完」，
  做不到，于是密钥永远不敢换。
- 现在允许同名多条：`demo:新key:600:10,demo:旧key:600:10`。两把都通过鉴权，
  算同一个调用方。轮换 = 加一条 → 客户端切 → 删一条，全程不停机（但每步要重启）。
- **`Key.ID` 删掉了，统一用 `Name`**：摘要会随密钥变，换 key 就重置限流桶和
  并发配额——轮换期间正好能刷一波。名字稳定，同名多密钥天然共用额度。
  名字不是秘密（配置里有、启动日志也打印），不会多泄漏。
- 同名条目配额必须一致，否则启动报错（「同一个调用方两套限额」没法解释）。
- `Names()` 去重、新增 `Callers()`；启动日志改成「N 个调用方 / M 把密钥」，
  轮换过渡期这两个数字不相等是预期的。
- 副作用：`task.api_key` 里存的值从摘要变成名字，升级那一刻在跑的老任务
  不计入新调用方的并发配额（一次性、自愈）。该列语义已改成「提交方标识」。

## 九期 案例写入异步化（本轮完成）

- `cases.Async` 装饰器：**只把 Add 变成入队即返回**，Recall / Delete / DeleteBefore 全透传。
  召回必须同步（开工前就要提示），下架与清理是运维动作、本来就该等结果。
- 队列满**丢新的不阻塞**：少存一条案例远好过让修复任务卡在收尾。丢时记日志 + 计数。
- 单 worker：向量是 CPU 上算的，并发两路只会互相抢核。
- `Close` 先排空再关底层——不排空的话每次滚动发布都丢最后几条。
- **顺带修了个老 bug**：`cmd/cr` 与 `cmd/mcp` 都靠 `defer k.Close()`，但
  `os.Exit` / `log.Fatal` 都不跑 defer。以前 Close 只关连接看不出问题，
  现在要排空写队列，不修就等于 CLI 修好的案例全丢。改成显式关闭再退出。
- 实测：日志顺序「已排队写入」→「任务完成」→「已存入案例库」，
  收尾路径不再等算向量与插库；`/healthz` 的 cases 显示 `milvus+async`。

## 十期 补齐测试空白（agent / app / config）

之前 `internal/agent`、`internal/app`、`internal/config` 三个包一个测试都没有，
而它们恰好是最容易静默出错的地方：决定 prompt 塞什么、没配中间件时退化成什么、
配错了怎么解析。

- **agent**：`buildUserPrompt` 四条分支（无案例时不出现案例小节、有案例时带
  「不要照抄」和顺序、空字段不留空小节、超长截断）。写用例时发现 `clip` 按字节
  硬切会劈开多字节字符，产出非法 UTF-8 进 prompt/SSE/库——已改成回退到字符边界。
- **app**：密钥装配三分支、embedder 选择与未知值报错、四个组件在无 Redis 时
  全部退化为 local、无 Milvus 返回空实现而非 nil、无 DSN 退化内存。
- **config**：整数/布尔/小数解析矩阵（重点是**非法输入回落默认值**，布尔写错
  当 false 会悄悄关开关）、`envInt` 与 `envIntAllowZero` 的区别、关键默认值
  不许变、`.env` 不覆盖已存在的环境变量。

## 十一期 可观测性补完（指标注册表 / 日志 / 追踪）

**指标（internal/metrics）**
- 从 api 包抽出来，因为 worker 也要暴露指标——它不接业务 HTTP，但恰恰是按 CPU
  扩的那一层，「处理了多少、现在几个在跑」不该只能靠数日志。
- 通用 Counter / Gauge / Summary + 文本导出。**标签按 key 排序归一化**：
  不排序的话 `route=x,code=200` 与 `code=200,route=x` 是两条序列，
  导出后标签重复，Prometheus 抓取端整批报错。
- 耗时按 `(方法, 路由)` 聚合，状态码只留在计数里（同路由 200/401 各出一条
  `_sum`/`_count` 就会重复标签）。
- `formatValue`：`_count` 出整数、`_sum` 固定六位小数（否则 0.4 秒显示成 0）。
- API 与 worker 共用 app 里那一个注册表；worker 的端口 `WORKER_METRICS_ADDR`
  默认不开（同机多 worker 会抢端口），只挂 `/metrics` 与 `/healthz`。
  端口 bind 失败只告警，任务照常跑。

**日志（internal/logging）**
- slog + JSON handler（`LOG_FORMAT=text` 换人读的），`LOG_LEVEL` 控级别。
- ctxHandler 从 context 补 trace_id / span_id / request_id；`WithAttrs`/`WithGroup`
  必须转发，否则 `logger.With(...)` 之后就丢标识。
- 存量 `log.Printf` 用一个 writer 桥接进 slog：否则一个进程里两种格式，
  采集端要写两套解析。桥接后 `log.SetFlags(0)`，时间戳交给 slog。

**追踪（internal/trace）**
- 手写 W3C traceparent，不引 OTel SDK：没有 collector/后端，引进来只会
  「spans 生成了一堆没人收」。有价值的是跨进程串起来，那就是 traceparent。
- `Continue`（接链路，不产日志）与 `Start`（开 span，结束时打一行）分工。
  HTTP 只 Continue（访问日志已足够），任务执行才 Start。
- 传播路径：HTTP 头 → 响应头回写 → `queue.Job.TraceParent` → worker 取出后
  `Continue` 再接 `Start`。老消息没有该字段就新开一条，解析失败不报错。
- `duration_ms` 用毫秒整数，不用 `slog.Duration`（编码成纳秒，Loki 里难过滤）。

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
go test ./internal/broker/ ./internal/lock/ ./internal/cancel/ -run Integration -v
$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
go test ./internal/store/ -run MySQL -v
$env:RABBITMQ_URL="amqp://codebug:codebug123@127.0.0.1:5672/"
go test ./internal/queue/ -run Integration -v
$env:MILVUS_ADDR="127.0.0.1:19530"
go test ./internal/cases/ -run Milvus -v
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
| 可观测性 | `/metrics` 输出 HTTP 计数/耗时 + 任务统计 + 实例身份；同路由 200+401 的耗时合并成一行 `_count 2`，计数仍按 code 分开 |
| 案例下架 | `DELETE /cases/<id>` → 200 `deleted:1`，Milvus 查不到；重复下架 → 404（第一版返回 200，被真机打脸） |
| 保留期清理 | 90 天前的案例被删、当天的留下；保留期配 0 时一次都不清理 |
| 遗留 worktree | 建 worktree 后不 Close（模拟被 kill）→ 时间拨回 2 小时 → `Sweep` 后目录消失、`git worktree list` 只剩主工作区 |
| 端到端回归 | 改动全部落地后跑一次真实修复：21s / 6 轮 succeeded，案例库重新入库 1 条，`tasks_total{succeeded}=4` |
| 案例写入异步化 | 日志顺序「已排队写入」→「任务完成」→「已存入案例库」，收尾路径不再等算向量与插库；`/healthz` 显示 `milvus+async` |
| 测试覆盖 | `internal/` 下除 `cmd/` 外每个包都有测试；补齐 agent（prompt 注入）、app（装配降级）、config（解析矩阵）三块原先的空白 |
| worker 指标 | API（`WORKER=false`）+ 独立 worker（`WORKER_METRICS_ADDR=:19091`）：worker 侧 `worker_tasks_total{succeeded}=1`、`active=0`；API 侧只有 HTTP 计数 |
| 跨进程追踪 | 客户端带固定 `traceparent` → API 的 `http` 行与 worker 的 `task.done`/`span.end` 行 trace_id 完全一致，worker 的 `parent_span_id` 指回 API 段 |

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
- **9091 被 compose 里的 Milvus 占着**（`docker-compose.yml` 里 `9091:9091` 给 Milvus 的健康检查/指标）：worker 指标端口第一次用 `:9091` 直接 bind 失败
  （日志有「Only one usage of each socket address」），换 `:19091` 才通。
  这个失败只告警、不影响任务执行，是故意的容错。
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
- 孤儿 worktree 只在**下次启动**时清理（门槛 1 小时），不会动当前进程正在用的。
- 案例清理只在 worker 的消费循环里跑，纯 API 实例不清理；也没有「条数上限」。
- 指标是每实例的：worker 不接 HTTP，没有 `/metrics`，只能看日志。
- 没有分布式追踪：只有 Request-ID + 文本日志，跨进程靠 grep。
- **案例写入是异步的**：队列 64 条、单 worker，满了丢新的；进程被强杀时队列里
  没写完的会丢（正常退出会排空）。
- **worker 指标端口默认不开**：要设 `WORKER_METRICS_ADDR`；跨实例看总量得靠 Prometheus 聚合。
- **追踪没有瀑布图**：只有 traceparent + span 日志，没有 OTel 的采样与批量上报；
  要看「哪个 span 慢」得自己按 `duration_ms` 排序。
- **日志全量写 stderr**：没有采样与分级落盘，`debug` 级别的量没压测过。
- **Milvus 删除是逻辑删除**，`deleteCount` 会把已删除的行再匹配一次——
  任何「用 deleteCount 判断是否存在」的写法都是错的。
- **Prometheus 文本格式不允许重复标签组合**：同一指标同名同标签出现两次，
  抓取端整批报错。耗时这类多状态码共享的指标必须单独聚合。

