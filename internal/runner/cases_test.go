package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
)

// fakeCases 是可编程的案例库桩。
type fakeCases struct {
	recall    []cases.Case
	recallErr error
	added     []cases.Case
	addErr    error

	deleted      []string
	deleteBefore []time.Time
	deleteCount  int64
	deleteErr    error

	trimCalls []int
	trimCount int64
	trimErr   error
}

func (f *fakeCases) Add(_ context.Context, c cases.Case) error {
	f.added = append(f.added, c)
	return f.addErr
}

func (f *fakeCases) Recall(context.Context, string, int) ([]cases.Case, error) {
	return f.recall, f.recallErr
}

func (f *fakeCases) Delete(_ context.Context, id string) (int64, error) {
	f.deleted = append(f.deleted, id)
	return f.deleteCount, f.deleteErr
}

func (f *fakeCases) DeleteBefore(_ context.Context, cutoff time.Time) (int64, error) {
	f.deleteBefore = append(f.deleteBefore, cutoff)
	return f.deleteCount, f.deleteErr
}

func (f *fakeCases) Trim(_ context.Context, max int) (int64, error) {
	f.trimCalls = append(f.trimCalls, max)
	return f.trimCount, f.trimErr
}

func (f *fakeCases) Mode() string { return "fake" }
func (f *fakeCases) Close() error { return nil }

func newCaseFixer(t *testing.T, fc *fakeCases) *Fixer {
	t.Helper()
	// 只测召回与入库，不碰引擎和锁，所以这两个依赖留空
	return NewFixer(nil, nil, fc, config.Config{
		InstanceID:   "test",
		MilvusAddr:   "127.0.0.1:19530", // 只要非空就算「启用」
		CaseTopK:     3,
		CaseMinScore: 0.25,
	})
}

// TestRecallHintsFiltersByScore 确认相似度不够的案例被丢掉。
// 噪音提示比没有提示更糟：它会把模型的注意力引到无关代码上。
func TestRecallHintsFiltersByScore(t *testing.T) {
	fc := &fakeCases{recall: []cases.Case{
		{ID: "good", Problem: "折扣边界错误", Summary: "改 >=", Diff: "-a\n+b", Score: 0.62},
		{ID: "noise", Problem: "空指针 panic", Summary: "加 nil 判断", Score: 0.11},
	}}
	r := newCaseFixer(t, fc)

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
	r := newCaseFixer(t, fc)

	if hints := r.recallHints(context.Background(), "任意问题"); hints != nil {
		t.Fatalf("召回失败应返回 nil，实际 %+v", hints)
	}
}

// TestRecallHintsDisabled 确认未配置 Milvus 时压根不去调。
func TestRecallHintsDisabled(t *testing.T) {
	fc := &fakeCases{recall: []cases.Case{{ID: "x", Score: 0.9}}}
	r := NewFixer(nil, nil, fc, config.Config{InstanceID: "test"}) // MilvusAddr 为空

	if hints := r.recallHints(context.Background(), "任意"); hints != nil {
		t.Fatalf("未启用时不该召回，实际 %+v", hints)
	}
}

// TestSaveCaseOnlyOnSuccess 确认只存成功的修复。
// 失败案例的「结论」本身就是错的，拿去提示模型只会带偏。
func TestSaveCaseOnlyOnSuccess(t *testing.T) {
	fc := &fakeCases{}
	r := newCaseFixer(t, fc)
	task := Request{CaseID: "t1", Repo: "D:/x", Problem: "折扣边界"}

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
	r := newCaseFixer(t, fc)

	// 不 panic、不返回错误就是通过——任务已经成功了，不该因为写案例库失败而改判
	r.saveCase(context.Background(), Request{CaseID: "t2"}, &agent.Report{OK: true})
}

// TestPruneCasesOnce 确认保留期换算成正确的截止时间。
// 算错方向（比如 +90 天）的后果是「把今天的案例全删了」，而且悄无声息。
func TestPruneCasesOnce(t *testing.T) {
	fc := &fakeCases{deleteCount: 3}
	r := New(Deps{
		Cases: fc,
		Cfg: config.Config{
			InstanceID:        "test",
			MilvusAddr:        "127.0.0.1:19530", // 非空即视为启用
			CaseRetentionDays: 90,
		},
	})

	r.pruneCasesOnce(context.Background())

	if len(fc.deleteBefore) != 1 {
		t.Fatalf("应该清理 1 次，实际 %d 次", len(fc.deleteBefore))
	}
	want := time.Now().AddDate(0, 0, -90)
	if diff := fc.deleteBefore[0].Sub(want); diff > time.Minute || diff < -time.Minute {
		t.Fatalf("截止时间算错了: 实际 %s，期望约 %s", fc.deleteBefore[0], want)
	}
}

// TestPruneByCount 确认「条数上限」单独配也能生效。
//
// 这是保留期之外的另一半：案例没过期，但已经太多了。只配条数上限时
// 不该去调按时间的清理——保留期为 0 的语义就是「不按时间删」。
func TestPruneByCount(t *testing.T) {
	fc := &fakeCases{trimCount: 5}
	r := New(Deps{Cases: fc, Cfg: config.Config{
		InstanceID:   "test",
		MilvusAddr:   "127.0.0.1:19530",
		CaseMaxCount: 100,
	}})

	r.pruneCasesOnce(context.Background())

	if len(fc.trimCalls) != 1 || fc.trimCalls[0] != 100 {
		t.Fatalf("应按上限 100 清理一次，实际 %v", fc.trimCalls)
	}
	if len(fc.deleteBefore) != 0 {
		t.Fatalf("保留期为 0 时不该按时间清理，实际 %d 次", len(fc.deleteBefore))
	}
}

// TestPruneByAgeAndCount 确认两个维度同时配时都执行。
func TestPruneByAgeAndCount(t *testing.T) {
	fc := &fakeCases{deleteCount: 2, trimCount: 3}
	r := New(Deps{Cases: fc, Cfg: config.Config{
		InstanceID:        "test",
		MilvusAddr:        "127.0.0.1:19530",
		CaseRetentionDays: 90,
		CaseMaxCount:      5000,
	}})

	r.pruneCasesOnce(context.Background())

	if len(fc.deleteBefore) != 1 || len(fc.trimCalls) != 1 {
		t.Fatalf("两个维度都该清理一次，实际 age=%d count=%d",
			len(fc.deleteBefore), len(fc.trimCalls))
	}
}

// TestPruneCountErrorDoesNotBlockAge 确认一个维度失败不影响另一个。
//
// 两者治的是不同的膨胀：因为「太多」删不掉，就连「太老」也不清了，
// 只会让库继续长。
func TestPruneCountErrorDoesNotBlockAge(t *testing.T) {
	fc := &fakeCases{deleteCount: 1, trimErr: errors.New("milvus down")}
	r := New(Deps{Cases: fc, Cfg: config.Config{
		InstanceID:        "test",
		MilvusAddr:        "127.0.0.1:19530",
		CaseRetentionDays: 30,
		CaseMaxCount:      100,
	}})

	r.pruneCasesOnce(context.Background())

	if len(fc.deleteBefore) != 1 {
		t.Fatal("按条数清理失败不该让按时间清理也跳过")
	}
}

// TestPruneCasesDisabled 覆盖两种「不该清理」的情况：保留期 0、案例库没启用。
func TestPruneCasesDisabled(t *testing.T) {
	cases := map[string]config.Config{
		"保留期为 0": {InstanceID: "test", MilvusAddr: "127.0.0.1:19530", CaseRetentionDays: 0},
		"未启用案例库": {InstanceID: "test", CaseRetentionDays: 90},
		"两者都不满足": {InstanceID: "test"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			fc := &fakeCases{deleteCount: 1}
			r := New(Deps{Cases: fc, Cfg: cfg})
			r.pruneCasesOnce(context.Background())
			if len(fc.deleteBefore) != 0 {
				t.Fatalf("不该清理，实际删了 %d 次", len(fc.deleteBefore))
			}
		})
	}
}

// TestPruneCasesErrorIsLogged 确认清理失败不会 panic，下个周期还会再试。
func TestPruneCasesErrorIsLogged(t *testing.T) {
	fc := &fakeCases{deleteErr: errors.New("milvus down")}
	r := New(Deps{Cases: fc, Cfg: config.Config{
		InstanceID: "test", MilvusAddr: "127.0.0.1:19530", CaseRetentionDays: 30,
	}})

	r.pruneCasesOnce(context.Background()) // 不 panic 即通过
}
