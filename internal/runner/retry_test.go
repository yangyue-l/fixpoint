package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
)

// TestFixerAbandonsWhenNoLongerNeeded 确认「排队等锁期间任务已有结论」时不再跑引擎。
//
// 场景是真的会发生的：消息重投 + 心跳误判（agent 编译很吃 CPU，10s 不响应
// 很常见）会让旧实例和新实例同时持有同一条任务。没有这道复核，后拿到锁的
// 那个会把已经跑完的任务再跑一遍，白烧一轮 token，还会覆盖掉已有结论。
func TestFixerAbandonsWhenNoLongerNeeded(t *testing.T) {
	eng := &fakeEngine{report: &agent.Report{OK: true}}
	f := newFixer(eng, coord.NewLocalLocker(), nil, config.Config{
		InstanceID: "test", RepoLockTTL: time.Minute, RepoLockWait: time.Second,
	})

	rep, err := f.Fix(context.Background(), Request{
		Repo:    t.TempDir(),
		Problem: "p",
		CaseID:  "t1",
		// 模拟：等锁期间别的实例把它跑完了
		StillValid: func(context.Context) bool { return false },
	})
	if !errors.Is(err, ErrAbandoned) {
		t.Fatalf("应返回 ErrAbandoned，实际 %v", err)
	}
	if rep != nil {
		t.Fatal("放弃执行时不该返回报告")
	}
	if eng.gotRepo != "" {
		t.Fatal("放弃执行时不该调用引擎")
	}
}

// TestFixerPassesResumeOptions 确认续跑参数一路透传到引擎。
//
// 这三个字段任何一个没接上，续跑就退化成「从 HEAD 重跑」，
// 而那种退化在结果里看起来和成功续跑一模一样——只有 Resumed 标记能区分。
func TestFixerPassesResumeOptions(t *testing.T) {
	eng := &fakeEngine{report: &agent.Report{OK: true, Resumed: true}}
	f := newFixer(eng, coord.NewLocalLocker(), nil, config.Config{
		InstanceID: "test", RepoLockTTL: time.Minute, RepoLockWait: time.Second,
	})

	rep, err := f.Fix(context.Background(), Request{
		Repo:          t.TempDir(),
		Problem:       "p",
		CaseID:        "t2",
		WorkID:        "root-1",
		ResumeDir:     "D:/tmp/resume-dir",
		KeepOnFailure: true,
		StillValid:    func(context.Context) bool { return true },
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if eng.gotOpts.WorkID != "root-1" {
		t.Fatalf("WorkID 未透传，实际 %q", eng.gotOpts.WorkID)
	}
	if eng.gotOpts.ResumeDir != "D:/tmp/resume-dir" {
		t.Fatalf("ResumeDir 未透传，实际 %q", eng.gotOpts.ResumeDir)
	}
	if !eng.gotOpts.KeepOnFailure {
		t.Fatal("KeepOnFailure 未透传")
	}
	if !rep.Resumed {
		t.Fatal("引擎报告的 Resumed 应原样带出")
	}
}
