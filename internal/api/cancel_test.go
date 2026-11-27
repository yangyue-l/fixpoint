package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cancel"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/store"
)

// recordingSignal 记录谁被取消了，用来断言「改库」和「发信号」两件事都做了。
type recordingSignal struct {
	mu   sync.Mutex
	ids  []string
	fail bool
}

func (s *recordingSignal) Request(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, taskID)
	if s.fail {
		return context.DeadlineExceeded
	}
	return nil
}

func (s *recordingSignal) Watch(context.Context, string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	return ch, func() {}
}

func (s *recordingSignal) Mode() string { return "recording" }
func (s *recordingSignal) Close() error { return nil }

func newCancelServer(t *testing.T, mem *store.Memory, sig cancel.Signal) *Server {
	t.Helper()
	return New(nil, config.Config{Model: "test-model", MaxWorkers: 1}, Deps{
		Store:  mem,
		Bus:    broker.NewLocal(),
		Locker: lock.NewLocal(),
		Queue:  queue.NewLocal(1, 0),
		Cancel: sig,
	})
}

func postCancel(t *testing.T, srv *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/cancel", nil)
	srv.Router().ServeHTTP(w, req)
	return w
}

// TestCancelTask 覆盖正常取消：库里必须变成 canceled，同时必须发出信号。
//
// 少任何一半都不行：只改库拦不住正在跑的实例，只发信号则排队中的任务
// 照样会被取走执行。
func TestCancelTask(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t-cancel", RepoPath: "D:/tmp/x", Problem: "边界错", Status: store.StatusRunning}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	sig := &recordingSignal{}
	srv := newCancelServer(t, mem, sig)

	w := postCancel(t, srv, task.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", w.Code, w.Body.String())
	}

	got, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	if got.Status != store.StatusCanceled {
		t.Fatalf("状态应为 canceled，实际 %s", got.Status)
	}
	if len(sig.ids) != 1 || sig.ids[0] != task.ID {
		t.Fatalf("取消信号没发出去: %v", sig.ids)
	}
}

// TestCancelTaskIdempotent 确认重复取消不报错。
func TestCancelTaskIdempotent(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t-twice", RepoPath: "D:/tmp/x", Problem: "x", Status: store.StatusPending}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	sig := &recordingSignal{}
	srv := newCancelServer(t, mem, sig)

	for i := 0; i < 2; i++ {
		if w := postCancel(t, srv, task.ID); w.Code != http.StatusOK {
			t.Fatalf("第 %d 次取消期望 200，实际 %d: %s", i+1, w.Code, w.Body.String())
		}
	}
}

// TestCancelTaskConflict 确认已结束的任务不能取消。
// 允许取消的话，统计里会出现「succeeded 的任务又被标成 canceled」这种脏数据。
func TestCancelTaskConflict(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t-done", RepoPath: "D:/tmp/x", Problem: "x", Status: store.StatusSucceeded}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	srv := newCancelServer(t, mem, &recordingSignal{})
	w := postCancel(t, srv, task.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，实际 %d: %s", w.Code, w.Body.String())
	}

	var body struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.Status != string(store.StatusSucceeded) {
		t.Fatalf("响应里应带上当前状态，实际 %q", body.Status)
	}
}

// TestCancelTaskNotFound 确认不存在的任务返回 404。
func TestCancelTaskNotFound(t *testing.T) {
	srv := newCancelServer(t, store.NewMemory(), &recordingSignal{})
	if w := postCancel(t, srv, "不存在"); w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d", w.Code)
	}
}

// TestCancelTaskSignalFailure 确认信号发不出去时仍然把状态落成 canceled。
//
// 取舍：库里已经是终态，任务再被取到也不会执行；只有「正在跑的那个」
// 可能继续烧。为一个可能已经在跑的任务把状态回滚成 running 更糟——
// 那会让排队中的任务被重新执行。
func TestCancelTaskSignalFailure(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t-sig-fail", RepoPath: "D:/tmp/x", Problem: "x", Status: store.StatusPending}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	srv := newCancelServer(t, mem, &recordingSignal{fail: true})
	if w := postCancel(t, srv, task.ID); w.Code != http.StatusOK {
		t.Fatalf("期望 200（状态已落库），实际 %d: %s", w.Code, w.Body.String())
	}

	got, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	if got.Status != store.StatusCanceled {
		t.Fatalf("状态应为 canceled，实际 %s", got.Status)
	}
}
