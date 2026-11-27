# codebug —— 自动改 bug 的 Go Agent

模块 `github.com/liu/codebug`，Go 1.26.4，工作区 `D:/code/go_agent/code_review`。
简历项目：gin 服务端为主体，MCP Server 与 CLI 共用同一套 agent 内核。
技术栈：gin + eino(ADK) + gorm/MySQL + Redis；Milvus 与 RabbitMQ 为可选项（未接入）。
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

## 已完成模块

```
cmd/{cr,mcp,server}          三个入口（都支持 .env 自动加载）
internal/agent               eino ADK 组装、prompt、Fix 闭环、OnEvent 回调
internal/tools               5 工具(list_dir/read_file/search/edit_file/run_cmd) + guard
internal/verify              build→vet→test，失败输出压缩
internal/workspace           worktree 生命周期 + diff(过滤二进制)
internal/store               接口 + gorm/MySQL + 内存双实现 + 真库集成测试
internal/api                 gin 路由、SSE 推流、异步任务+并发闸门、仓库锁接入
internal/broker              事件总线接口 + Redis Pub/Sub + 进程内降级
internal/lock                分布式锁接口 + Redis 实现 + 进程内降级
internal/mcpserver           官方 MCP Go SDK v1.8.0，fix_bug/verify_repo
migrations/001_init.sql      task / task_step
docker-compose.yml           redis:7-alpine + mysql:8.4（migration 自动执行）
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

## 待办（按简历价值排序）

1. **RabbitMQ 异步队列**（未开始）：替换 goroutine+信号量，解决重启丢任务；
   `api.Deps` 已预留扩展位。
2. **Milvus 历史案例召回**（未开始）：三期，需先攒够成功样本。
3. **鉴权与限流**（未开始）：现在 `/api/v1/*` 全裸奔，不能直接暴露公网。
4. **Linux/macOS 适配**（未开始）：worktree、路径、命令白名单都只按 Windows 调过。

## 运行方式

```bash
docker compose up -d          # redis + mysql（MySQL 首次启动自动建表）
# .env 里放 OPENAI_BASE_URL / OPENAI_API_KEY / OPENAI_MODEL / REDIS_ADDR / MYSQL_DSN
./bin/cr.exe fix -repo <路径> -problem "<报错>"
./bin/server.exe              # :8787，无 REDIS_ADDR / MYSQL_DSN 时自动降级
./bin/codebug-mcp.exe         # stdio，挂 Cursor / Claude Code
```

多实例：`HTTP_ADDR=:8789 INSTANCE_ID=B ./bin/server.exe`。
`GET /healthz` 直接暴露 `bus` / `lock` 模式，漏配 Redis 一眼可见。

集成测试（未设环境变量自动跳过，保证没装中间件的机器 `go test ./...` 也全绿）：

```powershell
$env:REDIS_ADDR="127.0.0.1:6379"
go test ./internal/broker/ ./internal/lock/ -run Integration -v
$env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
go test ./internal/store/ -run MySQL -v
```

store 集成测试用独立库 `codebug_test`，并每次重放 `migrations/001_init.sql`——
这样建表脚本本身也被验证，不会悄悄过期。

## 实测数据（可写简历）

单实例：7 轮完成修复；CLI 48.1s / 63.3s，HTTP+SSE 36.6s；补丁 2 行。

本轮（Docker Redis + MySQL，两实例 A:8787 / B:8789）：

| 场景 | 结果 |
|---|---|
| 跨实例 SSE：任务提交给 A，SSE 连 B | 23.9s 收到 17 条事件（database/sql 版）；gorm 版 20.8s / 18 条事件，succeeded，6 轮，diff 2 行 |
| 仓库锁：同一仓库并发提交到 A 与 B | B 排队 23.98s 拿到锁；两任务串行 46.7s（并行会 ~22s） |
| 看门狗续约 | TTL=1s，持有 2.5s 后锁仍被持有，剩余 TTL 826ms |
| MySQL 真库 | task/task_step 建表成功，18 条步骤正常落库；`/stats` 返回 avg_steps=6、avg_elapsed_ms=20572 |


Fixture：`D:/tmp-codebug-fixture`（折扣边界 `>` 应为 `>=`，测完仍保留 bug 供复跑）。

## 环境坑（避免重复踩）

- 本机 3306/6379 原是 WSL 端口转发且 `wsl.exe` 被安全策略禁用 → **已改用 Docker**，
  `docker-compose.yml` 一把起齐，两个镜像本地已有缓存。
- DSH 沙箱曾报 `grantWrite` 失败（workspace ACL 缺 WRITE_OWNER），
  用 `diagnose-windows-sandbox-acl` 脚本修好；备份在 `D:/code/go_agent/acl-recovery/`。
- `go mod tidy` 会因 segmentio 测试依赖报错，新增依赖请逐个 `go get <pkg>`。
- `D:/Cache/go-mod` 里 `segmentio/asm@v1.2.1` 曾是残缺副本，处理方式见 2026-11-27.md。
- MCP stdio 模式下 stdout 被协议独占，日志必须走 stderr。

## 已知限制（写简历时如实说明，别包装成分布式）

- 实时事件在订阅者积压时会被丢弃（刻意取舍：不阻塞 agent）；客户端重连可拿全量历史。
- Pub/Sub 不保存历史，`done` 可能丢失，靠 SSE 定时回查状态兜底（默认 10s）。
- 异步执行仍是 goroutine + 信号量，没有 MQ，重启会丢在跑的任务。
- 锁丢失会中止任务，但已写入 worktree 的改动不会自动回滚（worktree 会被删除，主仓库无污染）。
