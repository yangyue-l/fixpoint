package runner

import (
	"context"
	"testing"

	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/store"
)

func newTestRunner(t *testing.T) (*Runner, *store.Memory) {
	t.Helper()
	mem := store.NewMemory()
	r := New(Deps{
		Store:  mem,
		Bus:    broker.NewLocal(),
		Locker: lock.NewLocal(),
		Cfg:    config.Config{InstanceID: "test"},
	})
	return r, mem
}

// TestHandleSkipsTerminalTask 覆盖消息重投时的幂等保护。
//
// 场景：任务已经跑完，但 ack 没送到（进程正好退出），消息被重投。
// 这时绝不能再跑一遍——那会把已经验证通过的仓库再改一次。
func TestHandleSkipsTerminalTask(t *testing.T) {
	for _, status := range []store.Status{store.StatusSucceeded, store.StatusFailed, store.StatusCanceled} {
		r, mem := newTestRunner(t)
		ctx := context.Background()
		task := &store.Task{ID: "t-" + string(status), RepoPath: "D:/x", Problem: "y", Status: status}
		if err := mem.CreateTask(ctx, task); err != nil {
			t.Fatalf("建任务失败: %v", err)
		}

		if err := r.Handle(ctx, queue.Job{TaskID: task.ID, Repo: task.RepoPath, Problem: task.Problem}); err != nil {
			t.Fatalf("终态 %s 的任务应被跳过且不报错，实际: %v", status, err)
		}

		// 状态不能被改动，说明确实没进执行流程
		got, err := mem.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatalf("查任务失败: %v", err)
		}
		if got.Status != status {
			t.Fatalf("终态任务被改动了: %s → %s", status, got.Status)
		}
	}
}

// TestHandleMissingTask 确认读不到任务时返回 error，让消息进死信而不是被吞掉。
func TestHandleMissingTask(t *testing.T) {
	r, _ := newTestRunner(t)
	if err := r.Handle(context.Background(), queue.Job{TaskID: "不存在的任务"}); err == nil {
		t.Fatal("读不到任务应该返回 error，否则消息会被当成处理成功而丢弃")
	}
}
