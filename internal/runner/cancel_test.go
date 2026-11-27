package runner

import (
	"context"
	"testing"
	"time"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cancel"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/store"
	"github.com/liu/codebug/internal/verify"
)

// blockingEngine 模拟一个正在跑的任务：进入 Fix 后一直等 ctx 被取消。
type blockingEngine struct {
	started chan struct{}
}

func (b *blockingEngine) Fix(ctx context.Context, _, _ string, _ agent.Options) (*agent.Report, error) {
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *blockingEngine) VerifyRepo(context.Context, string) (verify.Result, error) {
	return verify.Result{}, nil
}

func (b *blockingEngine) Model() string { return "blocking" }

// TestHandleCanceledByCaller 是取消功能的端到端断言：
// 收到信号 → 中止执行 → 落成 canceled，而不是 failed。
//
// 记成 failed 会让取消污染失败率，也让人在排查时以为任务真的跑挂了。
func TestHandleCanceledByCaller(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	sig := cancel.NewLocal()
	eng := &blockingEngine{started: make(chan struct{})}

	cfg := config.Config{InstanceID: "test", RepoLockTTL: time.Minute}
	r := &Runner{
		d:  Deps{Store: mem, Bus: broker.NewLocal(), Cancel: sig, Cfg: cfg},
		fx: newFixer(eng, lock.NewLocal(), nil, cfg),
	}

	repo := t.TempDir()
	task := &store.Task{ID: "t-cancel", RepoPath: repo, Problem: "边界错", Status: store.StatusPending}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- r.Handle(ctx, queue.Job{TaskID: task.ID, Repo: repo, Problem: task.Problem})
	}()

	select {
	case <-eng.started:
	case <-time.After(5 * time.Second):
		t.Fatal("任务没有开始执行")
	}

	if err := sig.Request(ctx, task.ID); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("取消不该返回 error（否则消息会被重投再跑一遍）: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消信号没有让任务停下来")
	}

	got, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	if got.Status != store.StatusCanceled {
		t.Fatalf("状态应为 canceled，实际 %s（error=%q）", got.Status, got.Error)
	}
}

// TestHandleCanceledBeforeStart 覆盖排队窗口：任务还在队列里就被取消，
// worker 取到后应当直接跳过，一次都不执行。
func TestHandleCanceledBeforeStart(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	eng := &blockingEngine{started: make(chan struct{})}

	cfg := config.Config{InstanceID: "test", RepoLockTTL: time.Minute}
	r := &Runner{
		d:  Deps{Store: mem, Bus: broker.NewLocal(), Cancel: cancel.NewLocal(), Cfg: cfg},
		fx: newFixer(eng, lock.NewLocal(), nil, cfg),
	}

	task := &store.Task{ID: "t-pending-cancel", RepoPath: t.TempDir(), Problem: "x", Status: store.StatusCanceled}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	if err := r.Handle(ctx, queue.Job{TaskID: task.ID}); err != nil {
		t.Fatalf("终态任务应被跳过且不报错，实际: %v", err)
	}

	select {
	case <-eng.started:
		t.Fatal("已取消的任务不该被执行")
	case <-time.After(100 * time.Millisecond):
	}
}
