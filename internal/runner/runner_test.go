package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/obs"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/store"
)

func newTestRunner(t *testing.T) (*Runner, *store.Memory) {
	t.Helper()
	mem := store.NewMemory()
	r := New(Deps{
		Store:  mem,
		Bus:    broker.NewLocal(),
		Locker: coord.NewLocalLocker(),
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

// TestHandleCountsMetrics 确认任务结果进了指标。
//
// worker 不接业务 HTTP，这些数字是唯一能看到「处理了多少、失败多少、
// 现在几个在跑」的地方——没有它就只能靠数日志。
func TestHandleCountsMetrics(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{InstanceID: "test"}
	repo := t.TempDir()

	run := func(eng *fakeEngine) string {
		mem := store.NewMemory()
		reg := obs.NewRegistry()
		r := New(Deps{Store: mem, Bus: broker.NewLocal(), Cfg: cfg, Metrics: reg})
		r.fx = newFixer(eng, coord.NewLocalLocker(), nil, cfg) // 换成可控的假引擎

		task := &store.Task{ID: "t-mx", RepoPath: repo, Problem: "x", Status: store.StatusPending}
		if err := mem.CreateTask(ctx, task); err != nil {
			t.Fatalf("建任务失败: %v", err)
		}
		if err := r.Handle(ctx, queue.Job{TaskID: task.ID, Repo: repo}); err != nil {
			t.Fatalf("执行失败: %v", err)
		}

		var b strings.Builder
		reg.Export(&b)
		return b.String()
	}

	okOut := run(&fakeEngine{report: &agent.Report{OK: true}})
	if !strings.Contains(okOut, `fixpoint_worker_tasks_total{status="succeeded"} 1`) {
		t.Fatalf("成功的任务应该计入指标:\n%s", okOut)
	}
	if !strings.Contains(okOut, "fixpoint_worker_tasks_active 0") {
		t.Fatalf("任务结束后在跑数应回到 0:\n%s", okOut)
	}

	// 引擎报错 → 任务落成 failed，指标也要如实反映
	failOut := run(&fakeEngine{err: errors.New("模型超时")})
	if !strings.Contains(failOut, `fixpoint_worker_tasks_total{status="failed"} 1`) {
		t.Fatalf("失败的任务应该计入指标:\n%s", failOut)
	}
}

// TestHandleVerifyTask 确认 verify 任务只跑验证：不调修复引擎、不抢仓库锁。
//
// 这条路径以前是同步跑在 API 实例上的，现在和修复任务共用 worker，
// 走错分支的表现是「只想验证一下，结果模型开始改代码」。
func TestHandleVerifyTask(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	eng := &fakeEngine{report: &agent.Report{OK: true}}

	cfg := config.Config{InstanceID: "test"}
	r := New(Deps{Store: mem, Bus: broker.NewLocal(), Cfg: cfg})
	r.fx = newFixer(eng, coord.NewLocalLocker(), nil, cfg) // 换成可控的假引擎

	repo := t.TempDir()
	task := &store.Task{ID: "t-verify", RepoPath: repo, Kind: store.TaskKindVerify, Status: store.StatusPending}
	if err := mem.CreateTask(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}

	if err := r.Handle(ctx, queue.Job{TaskID: task.ID, Repo: repo}); err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if eng.gotRepo != "" {
		t.Fatal("verify 任务不该调修复引擎")
	}
	if !eng.verified {
		t.Fatal("verify 任务应该调 VerifyRepo")
	}

	got, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	if got.Status != store.StatusSucceeded || got.Stage != "test" {
		t.Fatalf("验证通过应落成 succeeded 并记下阶段，实际 status=%s stage=%q", got.Status, got.Stage)
	}
}
