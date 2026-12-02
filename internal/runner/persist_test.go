package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/store"
)

// flakyUpdateStore 让前 fails 次 UpdateTask 失败，用于验证终态落库的重试。
type flakyUpdateStore struct {
	store.Store
	fails int
	calls int
}

func (f *flakyUpdateStore) UpdateTask(ctx context.Context, t *store.Task) error {
	f.calls++
	if f.calls <= f.fails {
		return errors.New("db down")
	}
	return f.Store.UpdateTask(ctx, t)
}

// TestPersistTerminalRetriesOnce 确认一次 DB 抖动不会让任务永远停在 running。
func TestPersistTerminalRetriesOnce(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t1", RepoPath: "x", Problem: "y", Status: store.StatusRunning}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	fs := &flakyUpdateStore{Store: mem, fails: 1}
	r := New(Deps{Store: fs, Cfg: config.Config{InstanceID: "test"}})

	task.Status = store.StatusSucceeded
	if err := r.persistTerminal(ctx, task); err != nil {
		t.Fatalf("一次失败后应重试成功: %v", err)
	}
	if fs.calls != 2 {
		t.Fatalf("应调用两次（一次失败 + 一次重试），实际 %d", fs.calls)
	}
	got, err := mem.GetTask(ctx, "t1")
	if err != nil {
		t.Fatalf("读任务失败: %v", err)
	}
	if got.Status != store.StatusSucceeded {
		t.Fatalf("终态没写进去，实际 %s", got.Status)
	}
}

// TestPersistTerminalReturnsErrorAfterRetries 确认连续失败会返回错误，
// 交给队列转入死信，而不是静默把消息 ack 掉。
func TestPersistTerminalReturnsErrorAfterRetries(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	task := &store.Task{ID: "t2", RepoPath: "x", Problem: "y", Status: store.StatusRunning}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	fs := &flakyUpdateStore{Store: mem, fails: 5}
	r := New(Deps{Store: fs, Cfg: config.Config{InstanceID: "test"}})

	task.Status = store.StatusFailed
	if err := r.persistTerminal(ctx, task); err == nil {
		t.Fatal("连续失败应返回错误")
	}
	if fs.calls != 2 {
		t.Fatalf("最多重试一次，实际调用 %d 次", fs.calls)
	}
}
