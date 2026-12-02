package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.Memory, *broker.Local) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mem := store.NewMemory()
	bus := broker.NewLocal()
	cfg := config.Config{Model: "test-model", SSEPollInterval: 50 * time.Millisecond}
	srv := New(cfg, Deps{Store: mem, Bus: bus, Locker: coord.NewLocalLocker()})
	return srv, mem, bus
}

func newTask(t *testing.T, mem *store.Memory, status store.Status) *store.Task {
	t.Helper()
	task := &store.Task{ID: "task-1", RepoPath: "x", Problem: "y", Status: status, Stage: "test"}
	if err := mem.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	return task
}

func appendStep(t *testing.T, mem *store.Memory, seq int, kind, content string) {
	t.Helper()
	if err := mem.AppendStep(context.Background(), &store.Step{
		TaskID: "task-1", Seq: seq, Kind: kind, Content: content,
	}); err != nil {
		t.Fatalf("写步骤失败: %v", err)
	}
}

// TestSSETerminalTaskReplaysHistory 覆盖「任务已经结束才连上来」：
// 直接从库里回放步骤并收尾，不该挂着等一个永远不会来的事件。
func TestSSETerminalTaskReplaysHistory(t *testing.T) {
	srv, mem, _ := newTestServer(t)
	newTask(t, mem, store.StatusSucceeded)
	appendStep(t, mem, 1, "think", "先看代码")
	appendStep(t, mem, 2, "tool_call", "read_file")

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	srv.Router().ServeHTTP(w, req)

	body := w.Body.String()
	if n := strings.Count(body, "event: history"); n != 2 {
		t.Fatalf("应该回放 2 条历史，实际 %d 条\n%s", n, body)
	}
	if !strings.Contains(body, "event: done") {
		t.Fatalf("没有 done 收尾事件\n%s", body)
	}
}

// TestSSELiveStream 覆盖实时推流：事件到达客户端后由 Finish 关闭连接。
func TestSSELiveStream(t *testing.T) {
	srv, mem, bus := newTestServer(t)
	newTask(t, mem, store.StatusRunning)

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, req)
	}()

	time.Sleep(150 * time.Millisecond) // 等订阅建立
	ctx := context.Background()
	if err := bus.Publish(ctx, "task-1", agent.Event{Seq: 1, Kind: "think", Content: "定位到折扣边界"}); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	if err := bus.Publish(ctx, "task-1", agent.Event{Seq: 2, Kind: "tool_call", Tool: "edit_file"}); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = bus.Finish(ctx, "task-1")

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Finish 之后 SSE 连接没有关闭")
	}

	body := w.Body.String()
	if !strings.Contains(body, "折扣边界") {
		t.Fatalf("实时事件没推出去\n%s", body)
	}
	if !strings.Contains(body, "event: tool_call") {
		t.Fatalf("tool_call 事件没推出去\n%s", body)
	}
	if !strings.Contains(body, "event: done") {
		t.Fatalf("没有 done 收尾\n%s", body)
	}
}

// TestSSEPollFallback 覆盖 Pub/Sub 的固有缺陷：事件/结束信号丢了以后，
// 靠定时回查任务状态兜底，把漏掉的步骤从库里补齐并正常收尾。
func TestSSEPollFallback(t *testing.T) {
	srv, mem, _ := newTestServer(t)
	newTask(t, mem, store.StatusRunning)
	appendStep(t, mem, 1, "think", "第一步")

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, req)
	}()

	time.Sleep(150 * time.Millisecond) // 订阅 + 首轮回放完成

	// 模拟「事件只在别的实例上推过、本实例没收到」：只落库，不发布
	appendStep(t, mem, 2, "tool_result", "第二步")
	task, err := mem.GetTask(context.Background(), "task-1")
	if err != nil {
		t.Fatalf("取任务失败: %v", err)
	}
	task.Status = store.StatusSucceeded
	task.Stage = "test"
	if err := mem.UpdateTask(context.Background(), task); err != nil {
		t.Fatalf("更新任务失败: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("状态回查没有兜住，SSE 连接挂死了")
	}

	body := w.Body.String()
	if !strings.Contains(body, "第一步") || !strings.Contains(body, "第二步") {
		t.Fatalf("回查兜底没有把漏掉的步骤补齐\n%s", body)
	}
	if strings.Count(body, "event: done") != 1 {
		t.Fatalf("done 事件应该恰好一条\n%s", body)
	}
}

// TestSSEDoneOnlyOnce 覆盖「任务自己发的 done」+「总线关闭」不能各发一次：
// 两遍结束标记会让客户端重复收尾。
func TestSSEDoneOnlyOnce(t *testing.T) {
	srv, mem, bus := newTestServer(t)
	newTask(t, mem, store.StatusRunning)

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, req)
	}()

	time.Sleep(150 * time.Millisecond)
	ctx := context.Background()
	if err := bus.Publish(ctx, "task-1", agent.Event{Kind: "done", Content: "done"}); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = bus.Finish(ctx, "task-1")

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Finish 之后连接没有关闭")
	}
	if n := strings.Count(w.Body.String(), "event: done"); n != 1 {
		t.Fatalf("done 应该恰好一条，实际 %d 条\n%s", n, w.Body.String())
	}
}

// TestHealthzExposesModes 确认 /healthz 暴露运行模式——
// 多实例联调时靠它一眼看出哪个实例漏配了 Redis。
func TestHealthzExposesModes(t *testing.T) {
	srv, _, _ := newTestServer(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/healthz", nil)
	srv.Router().ServeHTTP(w, req)

	body := w.Body.String()
	for _, want := range []string{`"bus":"local"`, `"lock":"local"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("healthz 缺少 %s\n%s", want, body)
		}
	}
}

// TestSSEReplayCarriesStepID 确认回放事件带 task_step.id：
// 客户端要按它去重，而不是按「第几轮」的 seq。
func TestSSEReplayCarriesStepID(t *testing.T) {
	srv, mem, _ := newTestServer(t)
	newTask(t, mem, store.StatusSucceeded)
	appendStep(t, mem, 1, "think", "先看代码")

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	srv.Router().ServeHTTP(w, req)

	body := w.Body.String()
	if !strings.Contains(body, "id: 1") {
		t.Fatalf("回放事件应带 SSE id\n%s", body)
	}
	if !strings.Contains(body, `"id":1`) {
		t.Fatalf("事件体应包含 task_step.id\n%s", body)
	}
}

// TestSSEDedupesByStepID 覆盖「回放与实时重叠」：
// 同一条落库事件在两边各来一次，只能写出一条。
func TestSSEDedupesByStepID(t *testing.T) {
	srv, mem, bus := newTestServer(t)
	newTask(t, mem, store.StatusRunning)
	appendStep(t, mem, 1, "think", "历史事件")

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/tasks/task-1/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, req)
	}()

	time.Sleep(150 * time.Millisecond) // 等订阅 + 回放完成

	// 模拟同一条步骤又被实时推了一次（id 相同、内容故意不同以便断言）
	if err := bus.Publish(context.Background(), "task-1", agent.Event{
		ID: 1, Seq: 1, Kind: "think", Content: "重复事件",
	}); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = bus.Finish(context.Background(), "task-1")

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Finish 之后连接没有关闭")
	}

	body := w.Body.String()
	if !strings.Contains(body, "历史事件") {
		t.Fatalf("回放内容丢了\n%s", body)
	}
	if strings.Contains(body, "重复事件") {
		t.Fatalf("相同 id 的实时事件应被去重\n%s", body)
	}
	if n := strings.Count(body, "id: 1"); n != 1 {
		t.Fatalf("id=1 应只出现一次，实际 %d 次\n%s", n, body)
	}
}
