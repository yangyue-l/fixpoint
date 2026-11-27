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

// Task 是一次修复任务的完整记录。
type Task struct {
	ID        string    `json:"id"`
	RepoPath  string    `json:"repo_path"`
	Problem   string    `json:"problem"`
	Status    Status    `json:"status"`
	Stage     string    `json:"stage"`
	OK        bool      `json:"ok"`
	Steps     int       `json:"steps"`
	ElapsedMS int64     `json:"elapsed_ms"`
	Model     string    `json:"model"`
	Summary   string    `json:"summary"`
	Diff      string    `json:"diff"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Step 是 agent 执行过程中的一个可观测节点。
type Step struct {
	ID        int64     `json:"id"`
	TaskID    string    `json:"task_id"`
	Seq       int       `json:"seq"`
	Kind      string    `json:"kind"`
	ToolName  string    `json:"tool_name"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// Stats 是简历上那些量化指标的来源。
type Stats struct {
	Total       int64   `json:"total"`
	Succeeded   int64   `json:"succeeded"`
	Failed      int64   `json:"failed"`
	SuccessRate float64 `json:"success_rate"`
	AvgSteps    float64 `json:"avg_steps"`
	AvgElapsedM float64 `json:"avg_elapsed_ms"`
}

// Store 是存储层的唯一契约。
type Store interface {
	CreateTask(ctx context.Context, t *Task) error
	UpdateTask(ctx context.Context, t *Task) error
	GetTask(ctx context.Context, id string) (*Task, error)
	ListTasks(ctx context.Context, limit int) ([]*Task, error)
	AppendStep(ctx context.Context, s *Step) error
	ListSteps(ctx context.Context, taskID string) ([]*Step, error)
	Stats(ctx context.Context) (*Stats, error)
	Close() error
}
