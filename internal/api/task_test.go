package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/store"
)

// failingQueue 模拟 broker 不可用。
type failingQueue struct{}

func (failingQueue) Publish(context.Context, queue.Job) error { return errors.New("broker down") }
func (failingQueue) Consume(context.Context, queue.Handler) error {
	return nil
}
func (failingQueue) Mode() string { return "stub" }
func (failingQueue) Close() error { return nil }

// recordingQueue 记录投递内容，用来断言 API 到底把什么塞进了队列。
type recordingQueue struct {
	jobs []queue.Job
}

func (q *recordingQueue) Publish(_ context.Context, job queue.Job) error {
	q.jobs = append(q.jobs, job)
	return nil
}
func (q *recordingQueue) Consume(context.Context, queue.Handler) error { return nil }
func (q *recordingQueue) Mode() string                                 { return "stub" }
func (q *recordingQueue) Close() error                                 { return nil }

// TestCreateTaskPublishesJob 确认「提交任务」= 落库 + 投递，且投递内容完整。
//
// 字段丢一个，worker 那边就会拿不到参数（比如 max_iterations 变成 0），
// 表现是「任务跑得比预期久」这种很难查的问题。
func TestCreateTaskPublishesJob(t *testing.T) {
	mem := store.NewMemory()
	q := &recordingQueue{}
	srv := New(config.Config{Model: "test-model", MaxWorkers: 2}, Deps{
		Store: mem, Bus: broker.NewLocal(), Locker: coord.NewLocalLocker(), Queue: q,
	})

	body := `{"repo":"D:/tmp/x","problem":"边界错","max_iterations":7,"allow_test_edit":true}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/tasks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(q.jobs) != 1 {
		t.Fatalf("应该投递 1 条消息，实际 %d 条", len(q.jobs))
	}

	job := q.jobs[0]
	if job.TaskID != resp.ID {
		t.Fatalf("消息里的任务 ID 和响应不一致: %s vs %s", job.TaskID, resp.ID)
	}
	if job.Repo != "D:/tmp/x" || job.Problem != "边界错" || job.MaxIterations != 7 || !job.AllowTestEdit {
		t.Fatalf("投递内容丢了字段: %+v", job)
	}

	task, err := mem.GetTask(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("任务没落库: %v", err)
	}
	if task.Status != store.StatusPending {
		t.Fatalf("落库状态应为 pending，实际 %s", task.Status)
	}
}

// TestVerifyRepoEnqueues 确认 /verify 不再同步执行，而是投递一个 verify 任务。
//
// 同步版最长要占住 API 实例 300 秒（go build + vet + test），
// 期间同一个进程还要接提交请求和 SSE，等于被一个只读操作拖住。
func TestVerifyRepoEnqueues(t *testing.T) {
	mem := store.NewMemory()
	q := &recordingQueue{}
	srv := New(config.Config{Model: "test-model", MaxWorkers: 2}, Deps{
		Store: mem, Bus: broker.NewLocal(), Locker: coord.NewLocalLocker(), Queue: q,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/verify", strings.NewReader(`{"repo":"D:/tmp/x"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202（异步），实际 %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Kind != store.TaskKindVerify {
		t.Fatalf("响应里的 kind 应为 verify，实际 %q", resp.Kind)
	}
	if len(q.jobs) != 1 || q.jobs[0].Repo != "D:/tmp/x" {
		t.Fatalf("应投递 1 条验证任务，实际 %+v", q.jobs)
	}

	task, err := mem.GetTask(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("任务没落库: %v", err)
	}
	if task.Kind != store.TaskKindVerify {
		t.Fatalf("落库的 kind 应为 verify，实际 %q", task.Kind)
	}
}

// TestCreateTaskPublishFailure 覆盖投递失败：任务必须落成 failed 并返回 503。
//
// 不这么处理的话，任务会永远停在 pending，前端只能看到一个不动的进度条。
func TestCreateTaskPublishFailure(t *testing.T) {
	mem := store.NewMemory()
	srv := New(config.Config{Model: "test-model", MaxWorkers: 2}, Deps{
		Store: mem, Bus: broker.NewLocal(), Locker: coord.NewLocalLocker(), Queue: failingQueue{},
	})

	body := `{"repo":"D:/tmp/x","problem":"边界错"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/tasks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("期望 503，实际 %d: %s", w.Code, w.Body.String())
	}

	tasks, err := mem.ListTasks(context.Background(), 10)
	if err != nil {
		t.Fatalf("查列表失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("应该有 1 条任务，实际 %d 条", len(tasks))
	}
	if tasks[0].Status != store.StatusFailed {
		t.Fatalf("投递失败的任务应落成 failed，实际 %s", tasks[0].Status)
	}
	if !strings.Contains(tasks[0].Error, "投递失败") {
		t.Fatalf("失败原因没记下来: %q", tasks[0].Error)
	}
}
