package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/verify"
)

// fakeEngine 记录引擎收到的入参，并返回预设结果。
type fakeEngine struct {
	gotOpts  agent.Options
	gotRepo  string
	gotProb  string
	report   *agent.Report
	err      error
	verified bool
}

func (f *fakeEngine) Fix(_ context.Context, repo, problem string, opts agent.Options) (*agent.Report, error) {
	f.gotRepo, f.gotProb, f.gotOpts = repo, problem, opts
	if f.err != nil {
		return nil, f.err
	}
	return f.report, nil
}

func (f *fakeEngine) VerifyRepo(context.Context, string) (verify.Result, error) {
	f.verified = true
	return verify.Result{OK: true, Stage: "test"}, nil
}

func (f *fakeEngine) Model() string { return "fake-model" }

// TestFixerTakesRepoLockBeforeEngine 是这次改动的核心断言：
// 锁必须抢在引擎之前，否则「两个入口同时改一个仓库」还是会发生。
func TestFixerTakesRepoLockBeforeEngine(t *testing.T) {
	lk := coord.NewLocalLocker()
	repo := t.TempDir()

	name, err := coord.RepoName(repo)
	if err != nil {
		t.Fatalf("算锁名失败: %v", err)
	}
	held, err := lk.Acquire(context.Background(), name, time.Minute)
	if err != nil {
		t.Fatalf("预占锁失败: %v", err)
	}
	defer func() { _ = held.Release(context.Background()) }()

	eng := &fakeEngine{report: &agent.Report{OK: true}}
	f := newFixer(eng, lk, nil, config.Config{InstanceID: "test", RepoLockTTL: time.Minute})

	_, err = f.Fix(context.Background(), Request{Repo: repo, Problem: "x", CaseID: "t1"})
	if err == nil {
		t.Fatal("锁被占时应该失败，否则会并发改同一个仓库")
	}
	if !strings.Contains(err.Error(), "获取仓库锁失败") {
		t.Fatalf("错误信息应指向锁，实际: %v", err)
	}
	if eng.gotRepo != "" {
		t.Fatal("没拿到锁就不该调引擎")
	}
}

// TestFixerSharesLockAndCases 覆盖共用内核的完整链路：
// 召回结果注入引擎、hint 事件推给调用方、成功案例入库、锁用完即还。
func TestFixerSharesLockAndCases(t *testing.T) {
	lk := coord.NewLocalLocker()
	repo := t.TempDir()
	fc := &fakeCases{recall: []cases.Case{
		{ID: "old", Problem: "折扣边界错误", Summary: "改 >=", Diff: "-a\n+b", Score: 0.7},
		{ID: "noise", Problem: "无关", Score: 0.1},
	}}
	eng := &fakeEngine{report: &agent.Report{OK: true, Steps: 3, Summary: "改 >=", Elapsed: 2 * time.Second}}

	f := newFixer(eng, lk, fc, config.Config{
		InstanceID:   "test",
		MilvusAddr:   "127.0.0.1:19530",
		CaseTopK:     3,
		CaseMinScore: 0.62,
		RepoLockTTL:  time.Minute,
	})

	var events []agent.Event
	rep, err := f.Fix(context.Background(), Request{
		Repo:    repo,
		Problem: "折扣临界值判断错",
		CaseID:  "t2",
		OnEvent: func(ev agent.Event) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if !rep.OK {
		t.Fatal("应返回引擎的成功结果")
	}

	// 1) 召回结果被注入引擎，低分案例被丢掉
	if len(eng.gotOpts.Hints) != 1 || eng.gotOpts.Hints[0].Summary != "改 >=" {
		t.Fatalf("注入的提示不对: %+v", eng.gotOpts.Hints)
	}

	// 2) hint 事件推给了调用方（HTTP 靠它推 SSE、CLI 靠它打进度）
	if len(events) != 1 || events[0].Kind != "hint" {
		t.Fatalf("应发出 1 条 hint 事件，实际 %+v", events)
	}

	// 3) 成功案例入库，主键就是请求里那个
	if len(fc.added) != 1 || fc.added[0].ID != "t2" || fc.added[0].ElapsedMS != 2000 {
		t.Fatalf("入库内容不对: %+v", fc.added)
	}

	// 4) 锁已归还：同一个仓库能立刻再抢一次
	name, err := coord.RepoName(repo)
	if err != nil {
		t.Fatalf("算锁名失败: %v", err)
	}
	again, err := lk.Acquire(context.Background(), name, time.Minute)
	if err != nil {
		t.Fatalf("锁没被释放，下次修复会一直排队: %v", err)
	}
	_ = again.Release(context.Background())
}

// TestFixerFailsOnEngineError 确认引擎报错时不会写案例库——
// 没修好的东西进库只会污染下次的召回。
func TestFixerFailsOnEngineError(t *testing.T) {
	lk := coord.NewLocalLocker()
	fc := &fakeCases{}
	eng := &fakeEngine{err: errors.New("模型超时")}
	f := newFixer(eng, lk, fc, config.Config{
		InstanceID:  "test",
		MilvusAddr:  "127.0.0.1:19530",
		RepoLockTTL: time.Minute,
	})

	if _, err := f.Fix(context.Background(), Request{Repo: t.TempDir(), Problem: "x", CaseID: "t3"}); err == nil {
		t.Fatal("引擎报错应向上传递")
	}
	if len(fc.added) != 0 {
		t.Fatalf("失败的修复不该入库，实际写了 %d 条", len(fc.added))
	}
}

// TestFixerWithoutEngine 确认没引擎时报错而不是 panic。
func TestFixerWithoutEngine(t *testing.T) {
	f := NewFixer(nil, coord.NewLocalLocker(), nil, config.Config{InstanceID: "test"})
	if _, err := f.Fix(context.Background(), Request{Repo: t.TempDir(), Problem: "x"}); err == nil {
		t.Fatal("没有引擎应该报错")
	}
}
