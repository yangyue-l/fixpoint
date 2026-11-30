# 数据结构

分三组：**任务**（对外契约）、**执行**（一次修复的内部产出）、**案例**（跨任务复用）。
文件职责见 [structure.md](structure.md)，接口示例见 [api.md](api.md)。

## 一、关系

```
Task 1 ──── N  Step          执行过程的每一步，可回放
Task 1 ──── 1  Job           队列消息，不落库，丢了可以由库里的状态补
Task 1 ──── 1  Report        引擎产出，字段最终写回 Task
Task 1 ──── 0..1 Case        只有成功的修复才存，ID 复用 Task.ID
```

## 二、Task

既是领域模型，也是 gorm 模型与 HTTP 响应体。三者共用一份是有意的：
字段一共二十来个，拆三套只会多两处转换代码。

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | string(36) | UUID；同时是案例库主键 |
| `repo_path` | string(512) | 目标仓库绝对路径 |
| `problem` | text | 问题描述：用户原话 + 报错输出 |
| `kind` | fix / verify | `verify` 只跑构建与测试，不建 worktree、不抢锁 |
| `status` | 枚举 | 见下方状态机 |
| `stage` | 枚举 | 卡在哪一步，见下表 |
| `ok` | bool | 验收结论，来自 `verify` 而不是模型自述 |
| `steps` | int | ReAct 轮数（assistant 消息数） |
| `elapsed_ms` | int64 | 从开工到落库的总耗时 |
| `model` | string(64) | 用的哪个模型，换模型后对比数据要能区分 |
| `summary` | text | 模型最后一段说明（只留最后一段） |
| `diff` | mediumtext | 补丁，已排除二进制产物 |
| `base_commit` | string(40) | 补丁所基于的提交；`verify` 任务为空。`diff` 脱离基线无法定位，也无法判断能否 apply |
| `error` | text | 未通过时的原话（`stage` 的说明文字） |
| `caller` | string(64) | 调用方名字；空表示未开鉴权，不参与并发配额 |
| `retry_of` | string(36) | 续跑自哪次修复，指向该链的**第一次尝试**；空表示本次就是第一次。整条链靠它聚合，工作区也按它命名 |
| `resumed` | bool | 是否真的复用了上一次的工作区；`retry_of` 非空而它为 `false` 表示续跑退化成了从头重跑 |
| `tests_run` | int | 实际执行的测试函数数；`0` = 仓库无测试 |
| `changed_files` | int | 补丁涉及文件数，不含二进制 |
| `changed_lines` | int | 增删行数之和 |
| `prompt_tokens` / `completion_tokens` / `total_tokens` | int | 用量；网关不回 usage 时为 0（未知） |
| `cost_micros` | int64 | 成本，微元（1 元 = 1e6）：聚合口径，未配单价时为 0 |
| `cost_yuan` | float64 | 同一笔钱的元表示，读取时由微元算出；不入表（`gorm:"-"`） |
| `created_at` / `updated_at` | datetime(3) | 毫秒精度 |

### 状态机

```
          ┌──────────── 投递失败 ─────────────┐
          ▼                                  │
pending ──► running ──► succeeded            │
              │    └─► failed ◄──────────────┘
              └──────► canceled
```

- `pending → running` 发生在 worker 接手时，**早于抢仓库锁**——排队等锁也是一种「在跑」。
- `canceled` 只能从 `pending` / `running` 进入，终态不可逆；重复取消返回 200（幂等）。
- 消息重投时若已是终态，直接跳过（幂等消费）。

### stage 取值

| 值 | 含义 | `ok` |
|---|---|---|
| `done` | build / vet / test 全过 | true |
| `build` / `vet` / `test` | 真的没通过 | false |
| `notests` | 测试全过，但仓库没有任何用例，且开了 `require_tests` | false |
| `scope` | 测试全过，但补丁超过文件数/行数上限 | false |
| `budget` | token 预算耗尽，任务没跑完 | false |

`ok` 与 `stage` 不是严格等价：`ok=true` 时 `stage` 一定是 `done`，但 `stage=done`
且 `tests_run=0` 时，这次成功只有编译级强度——这是两个字段要一起看的原因。

## 三、Step

| 字段 | 说明 |
|---|---|
| `id` | 自增主键 |
| `task_id` | 所属任务 |
| `seq` | 第几轮；同一轮的多个工具调用共享同一个 seq |
| `kind` | `hint` / `think` / `tool_call` / `tool_result` / `done` / `error` |
| `tool_name` | 工具名，仅 `tool_*` 有值 |
| `content` | 内容，已按类型截断（think 1200、工具结果 800） |
| `created_at` | 写入时间 |

排序键是 `(seq, id)`：只按 seq 排，同一轮的两条记录顺序不稳定，回放会乱。

## 四、Job（队列消息）

| 字段 | 说明 |
|---|---|
| `task_id` | 任务 ID，worker 靠它回查库里的权威状态 |
| `repo` / `problem` | 冗余一份，老消息缺字段时回落用 |
| `max_iterations` | 单次覆盖轮数上限，0 用配置默认 |
| `allow_test_edit` | 是否允许改测试，默认 false |
| `traceparent` | 提交请求的 W3C 链路标识，让 worker 接上同一条链路 |

消息只是「有个任务该跑了」的提醒，**权威状态在库里**——所以它字段不全也能跑，
重投也不会出问题。

## 五、执行产出

### Report（引擎返回）

| 字段 | 说明 |
|---|---|
| `OK` | 最终判定（已叠加可信度守卫） |
| `Steps` | 轮数 |
| `Summary` | 模型最后一段说明 |
| `Diff` | 补丁 |
| `Verify` | 见下 |
| `Elapsed` | 引擎内部耗时，不落库（落库用 `elapsed_ms`） |
| `Change` | 改动规模 |
| `PromptTokens` / `CompletionTokens` / `TotalTokens` / `CostMicros` | 用量与成本 |

### verify.Result

| 字段 | 说明 |
|---|---|
| `OK` / `Stage` / `Output` / `Elapsed` | 通过与否、卡在哪、压缩后的报错 |
| `TestsRun` | 实际执行的测试函数数（表驱动的多个 case 算一个） |
| `TestsFailed` | 失败函数数 |

`Output` 是压缩过的：只留「文件:行号 / 失败用例 / 核心错误」，最多 120 行、
6000 字节。原始输出动辄几百行，原样回填会把上下文挤爆。

### workspace.ChangeStat

| 字段 | 说明 |
|---|---|
| `Files` | 改动文件数，**不含二进制**（编译产物是验证副产品） |
| `Added` / `Deleted` | 增删行数 |
| `Binary` | 二进制文件数，只计数不进行数统计 |
| `Lines()` | `Added + Deleted`，范围守卫用的就是它 |

## 六、Event（SSE 事件）

| 字段 | 说明 |
|---|---|
| `seq` | 与 Step 的 seq 对应，客户端据此去重（重投会产生重复 seq） |
| `kind` | `history` / `hint` / `think` / `tool_call` / `tool_result` / `error` / `done` |
| `tool` | 工具名 |
| `content` | 内容 |

`history` 是回放落库步骤时补的，不是实时事件；`done` 的 content 是最终的 `stage`。

## 七、Case（历史案例）

| 字段 | 说明 |
|---|---|
| `ID` | 等于 Task.ID |
| `Repo` | 来源仓库，只作展示，不参与相似度 |
| `Problem` | 问题描述（截断 4000 字节） |
| `Summary` | 结论（截断 2000） |
| `Diff` | 补丁（截断 4000） |
| `Steps` / `ElapsedMS` | 当时花了多少轮、多久 |
| `CreatedAt` | Unix 秒，保留期与容量上限都按它排序 |
| `Score` | 召回时的相似度，只在查询结果里有值，不入库 |

只存**成功**的修复，且写入是异步的（队列 64 条，满了丢新的）。

## 八、调用方与统计

### auth.Key

| 字段 | 说明 |
|---|---|
| `Name` | 调用方名字：限流桶、并发配额、日志都用它（换密钥不重置额度） |
| `RPM` / `TaskRPM` | 该调用方的两个桶上限，0 表示用全局默认 |
| `digest` | 密钥的 sha256，私有字段；明文不留存、不打印 |

同名多把密钥 = 轮换过渡期：两把都能通过鉴权，共用同一份额度。

### Stats（`GET /api/v1/stats`）

只统计**已结束**的任务（succeeded + failed），在跑的单独给 `inflight`——
两个口径混在一起会让成功率随负载抖动。

| 字段 | 说明 |
|---|---|
| `total` / `succeeded` / `failed` / `success_rate` | 基础计数 |
| `avg_steps` / `avg_elapsed_ms` | 平均轮数与耗时 |
| `avg_tokens` | 平均 token 用量 |
| `total_cost_micros` | 累计成本（微元，聚合口径） |
| `total_cost_yuan` | 累计成本（元，展示口径） |
| `inflight` | pending + running |

## 九、表结构

```sql
-- task：任务主表
id, repo_path, problem, kind, status, stage, ok, steps, elapsed_ms,
model, summary, diff, base_commit, error, api_key, retry_of, resumed, created_at, updated_at,
tests_run, changed_files, changed_lines,
prompt_tokens, completion_tokens, total_tokens, cost_micros

KEY idx_task_status_created (status, created_at)   -- 并发配额与列表
KEY idx_task_repo (repo_path(191))                 -- 按仓库排查
KEY idx_task_created (created_at)                  -- 列表倒序
KEY idx_task_retry_of (retry_of)                   -- 按修复链聚合「试了几次」

-- task_step：执行步骤
id, task_id, seq, kind, tool_name, content, created_at
KEY idx_step_task (task_id, seq)
```

`id` 既是主键，也是 SSE 事件的去重键（SSE 的 `id:` 字段）。`seq` 只是「第几轮」，
同一轮的多个工具调用/结果共享同一个值，不能拿它当唯一标识——回放查询用
`ORDER BY seq, id` 保证顺序稳定。

不用 AutoMigrate：建表语句要能 review、能进变更评审。新增迁移要手动执行，
Docker 只在首次建库时跑 `migrations/`。

## 十、不变量

1. **终态不可逆**：`succeeded` / `failed` / `canceled` 之后不会再变（重投直接跳过）。
2. **取消不算失败**：`canceled` 不计入成功率——混淆会让「模型不行」和「用户手快」看起来一样。
3. **只有成功的修复进案例库**：失败的经验会持续污染召回，而这比没有提示更糟。
4. **0 表示「未知或未启用」**：token、成本、用例数为 0 时不要当成「确实是零」，
   要当成「没采集到」；网关到底有没有返回用量由报告的 `usage_known` 明确标出。
5. **`caller` 为空不参与配额**：未开鉴权的实例没有稳定身份，按它计数没有意义。
6. **排名不可信**：Milvus 的 `deleteCount` 是逻辑删除匹配数，重复删除照样返回数字，
   所以「存不存在」要单独 query 确认。
