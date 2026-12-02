# 开发指南

面向「要在这个仓库里改东西」的场景。跑起来见 [README](../README.md)，
线上问题见 [operations.md](operations.md)。

---

## 一、目录职责

| 目录 | 职责 | 不该做的事 |
|---|---|---|
| `cmd/server` | HTTP 入口，默认也消费队列 | 不要在这里写业务逻辑 |
| `cmd/worker` | 纯执行入口（+ 可选只读指标端口） | 不要接业务请求 |
| `cmd/cr` | 命令行：`cr fix` / `cr verify` | 不要绕过 `runner.Fixer` 直接调引擎 |
| `cmd/mcp` | MCP Server（stdio） | 日志必须走 stderr，stdout 被协议独占 |
| `cmd/eval` | 评估：批量跑已知 bug 用例，出成功率 | 不要传 `CaseID`——写进案例库会让下一次评估被自己的答案污染 |
| `eval/cases` | 用例：一个目录一个独立模块 + `problem.txt` | 不要在用例目录里留 `.git`（评估会复制到临时目录再 init） |
| `internal/api` | 路由、中间件、SSE、任务投递 | **不要出现任何执行代码** |
| `internal/runner` | 执行层：消费队列、加锁、跑引擎、写结果 | 不要处理 HTTP |
| `internal/agent` | eino ADK 组装、prompt、Fix 闭环 | 不要直接操作队列/存储 |
| `internal/tools` | 5 个工具 + 越界防护 + 命令白名单 | 不要信任模型给的路径 |
| `internal/workspace` | worktree 生命周期、diff、遗留清理 | 不要碰主工作区 |
| `internal/verify` | build → vet → test + 输出压缩 | 不要相信模型的「已修复」 |
| `internal/store` | 接口 + gorm/MySQL + 内存双实现 | 不要用 AutoMigrate |
| `internal/app` | 装配根：把存储/队列/引擎/鉴权接起来 | 不要在这里写业务逻辑 |
| `internal/config` | 配置加载：`.env`（密钥）+ 本地 yaml（不进仓库） | 不要把模型密钥写进 yaml |
| `internal/broker` `coord` `queue` `ratelimit` | 四套「接口 + 中间件实现 + 进程内降级」 | 不要只写中间件实现 |
| `internal/cases` | 案例库：向量 + Milvus REST + 异步写 | 不要让它成为主链路依赖 |
| `internal/obs` | 日志 / 追踪 / 指标三件套 | 不要引入重量级第三方 SDK |

一句话概括分层：**HTTP 层不懂执行，执行层不懂 HTTP，两者只通过 store 与队列交换事实。**

---

## 二、不可推翻的约定

这几条是地基，改动前先想清楚代价：

1. **判定权在 verify**。模型说修好了不算，`go build → vet → test` 全绿才算。
2. **隔离用 detached worktree**。主工作区零污染，失败直接删目录。
3. **防作弊靠工具层**。prompt 里写「别改测试」是建议，工具层拒绝写 `*_test.go` 才是约束。
4. **任务派发只走队列**。`internal/api` 里禁止出现 `go runTask(...)`。
5. **执行入口只有 `runner.Fixer`**。MCP、CLI、队列都从这里进——否则「HTTP 有锁、CLI 裸跑」的历史会重演。
6. **降级要响亮**。没配中间件可以退化成进程内实现，但必须打日志，并且 `/healthz` 要能看出来。
7. **正确性依赖 fail-fast，增强依赖 fail-open**。Redis/MySQL/RabbitMQ 连不上就退出；Milvus/Ollama/限流器挂了就降级继续。
8. **密钥只在 `.env`**，不进代码、文档、提交、日志。
9. **鉴权排在限流之前**。反过来未认证请求也能消耗配额。

---

## 三、加一个新中间件

照 `lock` / `cancel` 的形状来，三步：

```go
// 1. 接口（唯一契约，带 Mode() 与 Close()）
type Foo interface {
    Do(ctx context.Context, x string) error
    Mode() string
    Close() error
}

// 2. Redis 实现（internal/foo/redis.go）
// 3. 进程内降级（internal/foo/local.go）
```

然后在 `internal/app/app.go` 里加一个 `buildFoo(cfg, rdb)`：

- `rdb == nil` → 返回 local 实现，并 `log.Println("未配置 REDIS_ADDR：...退化为进程内实现")`
- 连不上 → 如果是正确性依赖就 `return nil, err`，是增强就降级并告警

最后把它加进 `/healthz` 与 `fixpoint_instance_info` 的字段里，不然排障时看不到它。

---

## 四、加一个新接口

提交类接口的骨架是 `submit()`（`internal/api/router.go`）：

```go
task := &store.Task{ID: newID(), Kind: store.TaskKindXxx, Status: store.StatusPending, ...}
s.submit(c, task, queue.Job{TaskID: task.ID, ..., TraceParent: traceParentFrom(c)})
```

`submit` 负责：落库 → 投递 → 202；投递失败会把任务落成 `failed` 并返回 503
（不这么做任务会永远停在 pending）。投递是**等确认**的，返回 202 就代表消息已经被
broker 收下——别把这里改回「发出去就算成功」，那样 pending 会以另一种方式卡住。

新端点记得四件事：

1. 挂在 `v1` 组下（自动获得鉴权 + 限流）
2. 有副作用的接口考虑是否要过并发配额（`s.submitWithQuota`）
3. 指标与日志：`/metrics` 的 HTTP 计数是中间件自动打的；业务指标要自己 `Inc`
4. **同步文档**：`docs/api.md`（接口细节 + 错误码）、`README.md` 的接口表、`docs/structure.md`
   的包职责。三处漏一处，下次看文档的人就会被误导——这次就出现过「代码改了 `-o` 的用法，
   README 还写着已经改回来」这种情况

---

## 五、测试

```bash
go test ./...                    # 全部（未配中间件时集成测试自动 skip）
go test ./internal/api/ -v       # 单个包
```

### 两类测试

| 类型 | 依赖 | 何时跑 |
|---|---|---|
| 单元测试 | 无（Redis 用 miniredis 兜底） | 每次都跑，CI 里只有这一类 |
| 集成测试 | 真 Redis / MySQL / RabbitMQ / Milvus / Ollama | 设了环境变量才跑 |

集成测试靠环境变量判断依赖是否就绪，没配就 `t.Skip`——所以 CI 不需要中间件，
而本地可以跑全量：

```powershell
$env:REDIS_ADDR="127.0.0.1:6379"
$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
$env:RABBITMQ_URL="amqp://codebug:codebug123@127.0.0.1:5672/"
$env:MILVUS_ADDR="127.0.0.1:19530"
$env:OLLAMA_URL="http://127.0.0.1:11434"
go test ./... -count=1
```

或者直接 `Get-Content .env | ...` 把整份 `.env` 灌进环境变量。

### 写测试时注意

- **不要真的调模型**。执行层用 `runner.fakeEngine`（实现了 `runner.Engine` 接口），
  案例库用 `cases.Async` 包一个 fake store，队列用 `recordingQueue`。
- **集成测试要能重复跑**。Milvus 每次用独立集合、跑完 drop；MySQL 用独立库
  `codebug_test` 并重放迁移脚本。
- **断言行为，不断言日志文本**。日志格式会变，行为不该变。

### 评估（真调模型）

单元测试回答「代码有没有写错」，评估回答「它到底能不能修 bug」，两者不能互相替代。

```bash
go run ./cmd/eval                       # 全部用例
go run ./cmd/eval -only 04              # 只跑名字含 04 的
go run ./cmd/eval -repeat 3             # 同一用例跑三次，看稳不稳定
go run ./cmd/eval -json eval/last.json  # 留明细，便于和上一次的数字对比
```

加一个用例：在 `eval/cases/` 下新建目录，放四样东西。

| 文件 | 作用 |
|---|---|
| `go.mod` | 独立模块，否则会被父模块的 `go build ./...` 扫进去 |
| 业务代码 | 带着 bug 的代码 |
| `*_test.go` | 能暴露这个 bug 的测试。**没有测试的用例等于没验证** |
| `problem.txt` | 给 agent 的问题描述，写成用户原话 + 报错输出 |

评估**不写案例库**（不传 `CaseID`）。第二次跑如果召回到第一次的答案，
测出来的就不是模型能力，是缓存——这种数字没有任何意义。

---

## 六、提交约定

- 一个提交一件事，**代码与文档分开**（`feat:` 与 `docs:` 两个提交）
- 消息写「为什么」，不写「改了什么」——`git diff` 已经说明后者
- **不要 `git add -A`**：这个仓库里曾把临时文件和一个混进来的文档一起提交过
- 提交前跑一遍：`gofmt -l .`、`go build ./...`、`go vet ./...`、`go test ./...`

---

## 七、本地环境坑

这些是本机实际踩过的，不是通用建议：

| 现象 | 原因与处理 |
|---|---|
| 容器 healthy、密码也对，却报 `Access denied` 或 `NOAUTH Authentication required` | WSL 的 `wslrelay` 占了 `127.0.0.1:3306 / 6379`。Windows 上更具体的绑定优先，所以 `127.0.0.1:端口` 打到的其实是 WSL 里那个实例。**不用改 compose**，把 `config/config.yaml` 里的连接串换成 IPv6 回环（`tcp([::1]:3306)`、`redis_addr: "[::1]:6379"`）即可 |
| `missing go.sum entry` / `cannot find module providing package` | 模块缓存解压出了空目录。删掉 `D:/Cache/go-mod/<module>@<ver>` 再 `go mod download <module>` |
| `go mod tidy` 报错（segmentio 测试依赖） | 用 `go mod tidy` 前先备份 `go.mod`/`go.sum`；实在不行就逐个 `go get <pkg>` |
| `go install golangci-lint@...` 失败 | 这个环境的模块解析会把传递依赖拉到不兼容版本。CI 里用的是预编译二进制，不受影响 |
| worker 指标端口 bind 失败 | 9091 被 compose 里的 Milvus 占了（它用 9091 暴露自己的指标）。换个号，如 `:19091`。失败只告警，不影响任务执行 |
| MCP 客户端解析失败 | stdout 被 JSON-RPC 独占，任何 `fmt.Print` 都会污染协议流。日志一律 `log`/`slog`（stderr） |
| 案例召回突然失效 | 宿主机 Ollama 没起（`ollama serve`）。它不在 compose 里 |
| 换 embedder 后写入全失败 | 向量维度不匹配。启动时 `checkDim` 会拦，改 `CASE_COLLECTION` 或删集合 |
| 任务落库报 `Unknown column 'xxx' in 'field list'` | 新加的迁移没执行。迁移只在**首次建库**时自动跑，已有库要按编号手动执行（`docs/operations.md` 有命令）。注意集成测试用的 `codebug_test` 每次都会重放全部迁移，所以「单测绿」不代表线上库是新的 |

---

## 八、代码风格

- 注释写**为什么**，不写**是什么**。特别是「这个取舍的代价是什么」「不这么做会怎样」
- 中文注释 + 中文错误信息，与现有代码保持一致
- 错误信息要能让人行动：`"集合是 512 维，当前 embedder 是 1024 维，请删除该集合或改用其它 CASE_COLLECTION"` 好过 `"dim mismatch"`
- 新代码用 `slog.InfoContext(ctx, ...)` 带字段；存量的 `log.Printf` 会通过桥接输出成 JSON，不强制迁移
- **包文档只写一处**。Go 会把任何紧挨 `package` 子句的注释都当成包注释，同包多个文件
  都这么写，`go doc` 就会输出几段互不相关的话，`doc.go` 也就白放了。两种正确写法：
  让注释与 `package` 之间**空一行**（它就成了文件级说明），或者把注释挪到它真正描述的
  类型上（`coord` 的 `Locker` / `Signal` 就是这么改的）。改完用 `go doc <pkg>` 复查一眼。
