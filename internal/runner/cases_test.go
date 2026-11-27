package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/cases"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/store"
)

// fakeCases 是可编程的案例库桩。
type fakeCases struct {
	recall    []cases.Case
	recallErr error
	added     []cases.Case
	addErr    error
}

func (f *fakeCases) Add(_ context.Context, c cases.Case) error {
	f.added = append(f.added, c)
	return f.addErr
}

func (f *fakeCases) Recall(context.Context, string, int) ([]cases.Case, error) {
	return f.recall, f.recallErr
}

func (f *fakeCases) Mode() string { return "fake" }
func (f *fakeCases) Close() error { return nil }

func newCaseRunner(t *testing.T, fc *fakeCases) *Runner {
	t.Helper()
	return New(Deps{
		Cases: fc,
		Cfg: config.Config{
			InstanceID:   "test",
			MilvusAddr:   "127.0.0.1:19530", // 只要非空就算「启用」
			CaseTopK:     3,
			CaseMinScore: 0.25,
		},
	})
}

// TestRecallHintsFiltersByScore 确认相似度不够的案例被丢掉。
// 噪音提示比没有提示更糟：它会把模型的注意力引到无关代码上。
func TestRecallHintsFiltersByScore(t *testing.T) {
	fc := &fakeCases{recall: []cases.Case{
		{ID: "good", Problem: "折扣边界错误", Summary: "改 >=", Diff: "-a\n+b", Score: 0.62},
		{ID: "noise", Problem: "空指针 panic", Summary: "加 nil 判断", Score: 0.11},
	}}
	r := newCaseRunner(t, fc)

	hints := r.recallHints(context.Background(), "折扣临界值判断错")
	if len(hints) != 1 {
		t.Fatalf("只应保留 1 条高分案例，实际 %d 条", len(hints))
	}
	if hints[0].Summary != "改 >=" || hints[0].Score != 0.62 {
		t.Fatalf("保留的案例不对: %+v", hints[0])
	}
}

// TestRecallHintsErrorIsIgnored 确认案例库故障不影响修复。
func TestRecallHintsErrorIsIgnored(t *testing.T) {
	fc := &fakeCases{recallErr: errors.New("milvus down")}
	r := newCaseRunner(t, fc)

	if hints := r.recallHints(context.Background(), "任意问题"); hints != nil {
		t.Fatalf("召回失败应返回 nil，实际 %+v", hints)
	}
}

// TestRecallHintsDisabled 确认未配置 Milvus 时压根不去调。
func TestRecallHintsDisabled(t *testing.T) {
	fc := &fakeCases{recall: []cases.Case{{ID: "x", Score: 0.9}}}
	r := New(Deps{Cases: fc, Cfg: config.Config{InstanceID: "test"}}) // MilvusAddr 为空

	if hints := r.recallHints(context.Background(), "任意"); hints != nil {
		t.Fatalf("未启用时不该召回，实际 %+v", hints)
	}
}

// TestSaveCaseOnlyOnSuccess 确认只存成功的修复。
// 失败案例的「结论」本身就是错的，拿去提示模型只会带偏。
func TestSaveCaseOnlyOnSuccess(t *testing.T) {
	fc := &fakeCases{}
	r := newCaseRunner(t, fc)
	task := &store.Task{ID: "t1", RepoPath: "D:/x", Problem: "折扣边界"}

	// 失败的不存
	r.saveCase(context.Background(), task, &agent.Report{OK: false, Summary: "没修好"})
	if len(fc.added) != 0 {
		t.Fatalf("失败任务不该入库，实际写了 %d 条", len(fc.added))
	}

	// 成功的要存，且字段完整
	r.saveCase(context.Background(), task, &agent.Report{
		OK:      true,
		Steps:   6,
		Summary: "把 > 改成 >=",
		Diff:    "-case total > 200:\n+case total >= 200:",
		Elapsed: 21 * time.Second,
	})
	if len(fc.added) != 1 {
		t.Fatalf("成功任务应入库 1 条，实际 %d 条", len(fc.added))
	}
	got := fc.added[0]
	if got.ID != "t1" || got.Summary != "把 > 改成 >=" || got.Steps != 6 || got.ElapsedMS != 21000 {
		t.Fatalf("入库内容不对: %+v", got)
	}
	if got.CreatedAt == 0 {
		t.Fatal("created_at 应被填上")
	}
}

// TestSaveCaseErrorIsIgnored 确认写案例库失败不影响任务结果。
func TestSaveCaseErrorIsIgnored(t *testing.T) {
	fc := &fakeCases{addErr: errors.New("milvus down")}
	r := newCaseRunner(t, fc)

	// 不 panic、不返回错误就是通过——任务已经成功了，不该因为写案例库失败而改判
	r.saveCase(context.Background(), &store.Task{ID: "t2"}, &agent.Report{OK: true})
}
