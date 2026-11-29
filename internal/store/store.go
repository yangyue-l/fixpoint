// Package store 持久化任务与执行步骤。
//
// 设计取舍：先定接口再给两套实现（MySQL / 内存）。
// MySQL 是对外的正式实现；内存实现不是玩具——它让整个服务在没有数据库的
// 机器上也能跑通、能写单元测试，这对一个要长期演进的项目是必需的。
package store

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound 表示任务不存在，调用方用 errors.Is 判断。
var ErrNotFound = errors.New("task not found")

// Status 是任务状态机的取值。
type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// 任务类型。目前只有两种：修 bug、只跑验证。
//
// 做成显式的列，而不是「Problem 为空就当验证」这类隐式约定：
// 隐式约定在加第三种任务时必然出错，而且事后看库的人猜不出来。
const (
	TaskKindFix    = "fix"
	TaskKindVerify = "verify"
)

// Task 是一次修复任务的完整记录。
//
// 同时承担三种角色：领域模型、gorm 持久化模型、HTTP 响应体。
// 单模型是有意为之——字段一共十几个，拆成三套结构体只会多出两处转换代码；
// 真到了字段语义要分叉的那天再拆不迟。
type Task struct {
	ID        string `json:"id" gorm:"column:id;primaryKey;size:36"`
	RepoPath  string `json:"repo_path" gorm:"column:repo_path;size:512;not null"`
	Problem   string `json:"problem" gorm:"column:problem;type:text;not null"`
	Kind      string `json:"kind" gorm:"column:kind;size:16;not null;default:fix"`
	Status    Status `json:"status" gorm:"column:status;type:varchar(16);not null"`
	Stage     string `json:"stage" gorm:"column:stage;size:16"`
	OK        bool   `json:"ok" gorm:"column:ok"`
	Steps     int    `json:"steps" gorm:"column:steps"`
	ElapsedMS int64  `json:"elapsed_ms" gorm:"column:elapsed_ms"`
	Model     string `json:"model" gorm:"column:model;size:64"`
	Summary   string `json:"summary" gorm:"column:summary;type:text"`
	Diff      string `json:"diff" gorm:"column:diff;type:mediumtext"`
	// BaseCommit 是这份补丁所基于的提交（worktree 创建时的 HEAD）。
	//
	// 没有它，diff 只是一段无法定位的文本：既判断不了「现在还能不能 apply」，
	// 也说不清改动发生在哪个版本之上。验证类任务不建 worktree，此列为空——
	// 空串一律解释为「未采集」，不要当成某个真实的提交。
	BaseCommit string `json:"base_commit" gorm:"column:base_commit;size:40"`
	Error      string `json:"error" gorm:"column:error;type:text"`
	// Caller 是调用方名字（API Key 的 name 段），用于并发配额与日志标识。
	// 换密钥时名字不变，所以配额不会被重置；为空表示未启用鉴权时提交的任务，
	// 这类任务不参与并发配额计算。
	Caller string `json:"caller" gorm:"column:api_key;size:64"`
	// RetryOf 指向这条修复链上的第一次尝试；空表示本次就是第一次。
	//
	// 指向「第一次」而不是「上一次」是有意的：整条链上的所有尝试因此可以
	// 用同一个值聚合，worktree 也按它命名 —— 续跑接的是同一份工作区，
	// 而不是每次都从 HEAD 重开一个。链式依赖（A→B→C 各指上一级）会让
	// 「这条链一共试了几次」变成一次递归查询，得不偿失。
	RetryOf string `json:"retry_of" gorm:"column:retry_of;size:36"`
	// Resumed 表示这次真的复用了上一次失败留下的工作区。
	// RetryOf 非空而它为 false，说明续跑退化了——现场已被清理，等于从头重跑。
	// 这个区分必须留下来：否则「保留现场」这套机制即使一直没生效也看不出来。
	Resumed   bool      `json:"resumed" gorm:"column:resumed"`
	CreatedAt time.Time `json:"created_at" gorm:"column:created_at;autoCreateTime"`
	UpdatedAt time.Time `json:"updated_at" gorm:"column:updated_at;autoUpdateTime"`

	// —— 验收强度与成本 ——
	//
	// 这三组数字回答的都是「这次成功有多可信、花了多少钱」，
	// 光看一个 succeeded 是看不出来的：
	//   TestsRun = 0  说明仓库没有测试，通过只是编译级；
	//   ChangedLines   过大说明模型在乱试；
	//   CostMicros     是这次修复的真实代价。
	TestsRun         int   `json:"tests_run" gorm:"column:tests_run"`
	ChangedFiles     int   `json:"changed_files" gorm:"column:changed_files"`
	ChangedLines     int   `json:"changed_lines" gorm:"column:changed_lines"`
	PromptTokens     int   `json:"prompt_tokens" gorm:"column:prompt_tokens"`
	CompletionTokens int   `json:"completion_tokens" gorm:"column:completion_tokens"`
	TotalTokens      int   `json:"total_tokens" gorm:"column:total_tokens"`
	CostMicros       int64 `json:"cost_micros" gorm:"column:cost_micros"`

	// CostYuan 是给人看的金额（元），由 CostMicros 换算，只出现在响应里。
	//
	// 为什么存两份：聚合必须用整数（浮点累加几万次会飘，金额飘是事故级问题），
	// 但把微元直接丢给调用方等于让人自己做除法——「25800」没人能一眼看出是
	// 2 分 5 厘 8 毫。所以库里存微元，响应里同时给元，各取所需。
	// gorm:"-" 让它不进表，否则 AutoMigrate 会凭空多一列且与微元列不一致。
	CostYuan float64 `json:"cost_yuan" gorm:"-"`
}

// fillDerived 填充只用于展示的派生字段。读取路径统一走它，避免漏填。
func (t *Task) fillDerived() {
	if t == nil {
		return
	}
	t.CostYuan = float64(t.CostMicros) / 1e6
}

// KindOrFix 返回任务类型，空值按 fix 处理。
// 老数据（kind 列加上之前写的行）和手工插入的行都会是空串。
func (t *Task) KindOrFix() string {
	if t.Kind == "" {
		return TaskKindFix
	}
	return t.Kind
}

// Step 是 agent 执行过程中的一个可观测节点。
type Step struct {
	ID        int64     `json:"id" gorm:"column:id;primaryKey;autoIncrement"`
	TaskID    string    `json:"task_id" gorm:"column:task_id;size:36"`
	Seq       int       `json:"seq" gorm:"column:seq"`
	Kind      string    `json:"kind" gorm:"column:kind;size:24"`
	ToolName  string    `json:"tool_name" gorm:"column:tool_name;size:64"`
	Content   string    `json:"content" gorm:"column:content;type:mediumtext"`
	CreatedAt time.Time `json:"created_at" gorm:"column:created_at;autoCreateTime"`
}

// Stats 是简历上那些量化指标的来源。
type Stats struct {
	Total       int64   `json:"total"`
	Succeeded   int64   `json:"succeeded"`
	Failed      int64   `json:"failed"`
	SuccessRate float64 `json:"success_rate"`
	AvgSteps    float64 `json:"avg_steps"`
	AvgElapsedM float64 `json:"avg_elapsed_ms"`
	// Inflight 是还没跑完的任务数（pending + running）。
	// 单独给一个字段而不是让调用方自己减：多实例下「有多少活在跑」是最常被问的数字，
	// 而 Total 只统计已结束的任务，减不出来。
	Inflight int64 `json:"inflight"`
	// AvgTokens 与 TotalCostMicros 回答「一次修复要花多少」。
	// 只看成功率会被「便宜但经常失败」的配置骗过去，成本必须一起看。
	AvgTokens       float64 `json:"avg_tokens"`
	TotalCostMicros int64   `json:"total_cost_micros"`
	// TotalCostYuan 是上面的元表示：报表要的是「多少钱」，
	// 而微元是给聚合用的中间量，不该成为调用方的必答题。
	TotalCostYuan float64 `json:"total_cost_yuan"`
}

// Store 是存储层的唯一契约。
type Store interface {
	CreateTask(ctx context.Context, t *Task) error
	UpdateTask(ctx context.Context, t *Task) error
	GetTask(ctx context.Context, id string) (*Task, error)
	ListTasks(ctx context.Context, limit int) ([]*Task, error)
	AppendStep(ctx context.Context, s *Step) error
	ListSteps(ctx context.Context, taskID string) ([]*Step, error)
	// CountInflight 统计某调用方还没跑完的任务数（pending + running）。
	// 用于「按调用方的并发上限」：状态一变计数自动下降，不需要显式增减。
	CountInflight(ctx context.Context, caller string) (int, error)
	// CountActiveRetries 统计某条修复链上还在跑的任务数（pending + running）。
	//
	// 用于续跑幂等：同一条链同时只允许一个尝试在跑。否则手抖点两次、
	// 客户端重试，就会各建一条任务、各花一份 token，而它们读的是同一个工作区，
	// 后一份几乎必然是在前一份没跑完的中间状态上动手。
	CountActiveRetries(ctx context.Context, retryOf string) (int, error)
	Stats(ctx context.Context) (*Stats, error)
	Close() error
}
