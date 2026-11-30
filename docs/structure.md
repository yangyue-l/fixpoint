# 项目结构

面向「某个文件到底在干什么」的场景。字段与状态机见 [data-model.md](data-model.md)，
跑起来见 [README](../README.md)。

## 一、分层

```
接入    cmd/*  internal/api  internal/auth  internal/ratelimit
执行    internal/runner  internal/agent  internal/tools  internal/verify  internal/workspace
支撑    internal/store  internal/queue  internal/broker  internal/coord  internal/cases
基础    internal/config  internal/obs  internal/app
```

依赖只能往下走：`api` 不认识 `agent`，`store` 不认识 `api`。
`app` 是唯一的例外——它的职责就是把所有东西装到一起，所以它谁都认识。

## 二、文件树

```
code_review/
├── go.mod / go.sum              模块定义（Go 1.26，仅在 Windows 下验证）
├── docker-compose.yml           redis / mysql / rabbitmq / milvus(+etcd+minio)
├── .env.example                 密钥模板：模型密钥、调用方密钥
├── config/
│   ├── config_example.yaml      配置模板：端口、超时、连接串
│   └── config.yaml              本地实配（含密码，不进仓库）
├── README.md                    总览：为什么这么设计、实测数据
├── CHANGELOG.md                 按能力演进记录取舍与验证
├── docs/                        本目录：api / operations / development / structure / data-model
├── migrations/                  建表脚本，按序号执行；新增要手动应用
├── eval/cases/                  评估用例，每个目录一个独立模块 + problem.txt
├── .github/workflows/ci.yml     windows-latest：gofmt → build → vet → test
│
├── cmd/                         五个入口，共用 internal/app 的装配
│   ├── server/main.go           HTTP 服务：装配 → 路由 → 可选同时消费队列
│   ├── worker/main.go           纯执行进程：只消费队列，不接业务 HTTP
│   ├── cr/main.go               CLI：cr fix / cr verify，进度写 stderr、结论写 stdout
│   ├── mcp/main.go              MCP Server（stdio）：给 AI 编辑器调，日志必须走 stderr
│   └── eval/main.go             评估：跑固定题库，输出成功率 / 轮数 / 耗时 / 成本
│
└── internal/
    ├── app/app.go               装配根：Build（HTTP 用，连不上就退出）与 BuildKernel（CLI/MCP 用，可降级）
    │
    ├── api/                     只做 HTTP，不含任何执行逻辑
    │   ├── router.go            Server 结构、路由注册、任务提交/查询/取消、统计、案例下架
    │   ├── middleware.go        鉴权（常量时间比对）→ 限流（双桶）→ 并发上限，顺序不可换
    │   ├── observe.go           Request-ID 生成/回写、traceparent 续接、访问日志、panic 兜底
    │   ├── sse.go               事件流：先订阅再回放落库步骤，最后靠定时回查兜底
    │   └── metrics.go           HTTP 指标：按 (方法, 路由模板) 聚合耗时，状态码只进计数
    │
    ├── auth/keys.go             API Key 解析、sha256 化、同名多密钥轮换
    │
    ├── ratelimit/               令牌桶
    │   ├── ratelimit.go         Limiter 接口与请求结构
    │   ├── redis.go             Lua 脚本，多实例共享；时间戳由 Go 传入便于测试
    │   └── local.go             进程内降级（实际额度 = 配额 × 实例数）
    │
    ├── runner/                  执行层：任务从哪来、跑完怎么写回去
    │   ├── runner.go            消费队列、取消监听、终态落库（失败重试）、续跑 prompt、案例定期清理
    │   └── fixer.go             三入口共用内核：抢仓库锁 → 复核任务 → 召回案例 → 跑引擎 → 存案例
    │
    ├── agent/                   模型侧
    │   ├── engine.go            eino ADK 组装、ReAct 循环、token 累计与 usage 未知标记、结果可信度判定（judge）、工作区复用与失败保留
    │   └── prompt.go            system prompt、用户 prompt（问题 + 历史案例 + 验收要求）、截断
    │
    ├── tools/                   模型能碰到的全部能力，只有 5 个
    │   ├── registry.go          Build：把 5 个工具装成一套，并做路径越界防护
    │   ├── fs.go                list_dir / read_file / edit_file（写测试文件默认被拒）
    │   ├── search.go            search：正则 + glob，不上向量
    │   └── shell.go             run_cmd：命令白名单（构建/检查/测试/看差异），拒绝 shell 元字符
    │
    ├── verify/goverify.go       build → vet → test；解析 -json 统计真实用例数；失败输出压缩（超时杀进程树、输出有上限）
    │
    ├── proc/                    外部命令执行的两个兜底
    │   ├── proc.go              Setup：取消时杀整棵进程树、限制 I/O 等待
    │   ├── proc_windows.go      taskkill /T /F
    │   ├── proc_unix.go         进程组 + SIGKILL
    │   └── buffer.go            CappedBuffer：保留头尾、限制内存
    │
    ├── textutil/textutil.go     按字节截断但不切断 UTF-8 字符
    │
    ├── workspace/               隔离与度量
    │   ├── worktree.go          detached worktree 的创建/复用/关闭、diff（排除二进制）、改动规模统计
    │   ├── patch.go             取基线提交、把补丁打回仓库（先 numstat 再 check，失败不动工作区）
    │   └── sweep.go             清理被 kill 的进程留下的 worktree（目录年龄 > 1h）
    │
    ├── store/                   持久化，接口 + 两套实现
    │   ├── store.go             Task / Step / Stats 模型与 Store 接口
    │   ├── mysql.go             gorm 实现：DSN 归一化、白名单更新、统计聚合
    │   └── memory.go            进程内实现：无数据库也能跑通全链路与单测
    │
    ├── queue/                   任务派发
    │   ├── queue.go             Queue 接口与 Job（含 TraceParent、MaxIterations）
    │   ├── amqp.go              RabbitMQ：quorum 队列 + 死信 + prefetch 当并发闸门 + 发布确认
    │   └── local.go             进程内队列（重启丢在跑的任务）
    │
    ├── broker/                  跨实例事件广播
    │   ├── broker.go            Bus 接口与事件信封（event / done）
    │   ├── redis.go             Pub/Sub：不存历史，靠 SSE 回查兜底
    │   └── local.go             进程内广播（仅同进程可见）
    │
    ├── coord/                   多实例协调原语
    │   ├── doc.go               包文档（为什么把 lock 与 cancel 合成一个包）
    │   ├── lock.go              Locker 接口、Handle（续约/释放/失锁通知）、仓库名归一化
    │   ├── lock_redis.go        SET NX PX + Lua 比较删除 + 看门狗按 TTL/3 续约
    │   ├── lock_local.go        进程内互斥（单实例兜底）
    │   ├── cancel.go            Signal 接口：请求取消 / 监听取消
    │   ├── cancel_redis.go      PUBLISH 叫醒 + SET 留存 24h（先订阅再查标记）
    │   └── cancel_local.go      进程内取消（只能取消本实例上的任务）
    │
    ├── cases/                   历史案例库：只存成功的修复
    │   ├── cases.go             Case 模型、Store 接口、Noop、字段截断
    │   ├── async.go             只把 Add 变入队，其余同步；Close 先排空
    │   ├── embedder.go          哈希向量兜底（字符 n-gram）
    │   ├── ollama.go            本地 bge-m3（问题含内部代码，不外发）
    │   └── milvus.go            Milvus REST：建集合、插入、检索、按条件删、容量压缩
    │
    ├── obs/                     可观测性三件套
    │   ├── doc.go               包文档（为什么把日志/追踪/指标合成一个包）
    │   ├── logging.go           slog 装配、自动注入 trace_id / request_id、标准库日志桥接
    │   ├── trace.go             W3C traceparent 解析与生成、span 生命周期
    │   └── metrics.go           指标注册表 + Prometheus 文本导出（手写，不引 SDK）
    │
    ├── config/                  配置加载（yaml 在项目根的 config/ 目录，不在这里）
    │   ├── config.go            Config、Load、环境变量覆盖、默认查找路径
    │   ├── file.go              fileConfig（yaml 结构）与默认值
    │   └── dotenv.go            .env 解析（已存在的环境变量不覆盖）
    │
    └── mcpserver/server.go      MCP 工具实现：把 fix / verify 暴露给编辑器
```

每个包里的 `*_test.go` 与实现同名，测的就是那个实现；`*_integration_test.go`
需要真实中间件，没配环境变量时自动跳过，所以 CI 不需要容器。

## 三、依赖方向

```
cmd/*            → app
app              → 全部
api              → store queue broker coord obs cases config auth ratelimit
runner           → agent store broker coord cases queue obs config
agent            → tools verify workspace config obs textutil
tools            → proc textutil
verify           → proc textutil
workspace        → （无内部依赖）
store            → obs（仅日志）
queue/broker     → obs
coord            → obs
cases            → obs textutil
config           → （无内部依赖）
obs              → （无内部依赖）
proc             → （无内部依赖）
textutil         → （无内部依赖）
```

被违反时最典型的症状：在 `store` 里 import `api` 会形成环；在 `api` 里直接调
`agent.Fix` 会让「换执行方式要改 HTTP 层」——一条铁律就是从这里来的。
