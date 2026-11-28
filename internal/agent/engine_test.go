package agent

import (
	"testing"

	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/verify"
	"github.com/liu/codebug/internal/workspace"
)

// TestJudgeDowngradesWeakEvidence 覆盖「验证通过但证据不够」的三种改判。
//
// 这一层是这次改动的核心：go test 全绿只说明「现有用例没被破坏」，
// 说明不了「bug 真修好了」。三种情况必须能从成功里摘出来，
// 否则它们会混进成功率，把「编译过」冒充成「修对了」。
func TestJudgeDowngradesWeakEvidence(t *testing.T) {
	e := New(config.Config{
		MaxChangedFiles: 3,
		MaxChangedLines: 50,
		RequireTests:    true,
	})
	pass := verify.Result{OK: true, Stage: "done", Output: "全部通过", TestsRun: 4}

	// 正常情况：有测试、改动小，不该改判
	if got := e.judge(pass, workspace.ChangeStat{Files: 1, Added: 3, Deleted: 1}, false, 0); !got.OK {
		t.Fatalf("证据充分时不该改判，实际 stage=%s", got.Stage)
	}

	// 1. 仓库没有测试：只有编译级强度
	noTests := verify.Result{OK: true, Stage: "done", TestsRun: 0}
	got := e.judge(noTests, workspace.ChangeStat{Files: 1}, false, 0)
	if got.OK || got.Stage != "notests" {
		t.Fatalf("无测试时应改判为 notests，实际 ok=%v stage=%s", got.OK, got.Stage)
	}

	// 2. 改动文件数超限
	got = e.judge(pass, workspace.ChangeStat{Files: 4}, false, 0)
	if got.OK || got.Stage != "scope" {
		t.Fatalf("文件数超限应改判为 scope，实际 ok=%v stage=%s", got.OK, got.Stage)
	}

	// 3. 改动行数超限（41+10=51 > 50）
	got = e.judge(pass, workspace.ChangeStat{Files: 1, Added: 41, Deleted: 10}, false, 0)
	if got.OK || got.Stage != "scope" {
		t.Fatalf("行数超限应改判为 scope，实际 ok=%v stage=%s", got.OK, got.Stage)
	}

	// 改判后现场信息不能丢：事后要能知道当时跑了几条断言
	if got.TestsRun != 4 {
		t.Fatalf("改判不应丢掉用例数，实际 %d", got.TestsRun)
	}
}

// TestJudgeBudgetExhausted 确认预算烧完时不会因为「碰巧测试通过」算成功。
func TestJudgeBudgetExhausted(t *testing.T) {
	e := New(config.Config{TokenBudget: 100})
	pass := verify.Result{OK: true, Stage: "done", TestsRun: 4}

	got := e.judge(pass, workspace.ChangeStat{Files: 1}, true, 100)
	if got.OK || got.Stage != "budget" {
		t.Fatalf("预算耗尽应改判为 budget，实际 ok=%v stage=%s", got.OK, got.Stage)
	}
	if got.Output == "" {
		t.Fatal("必须说明为什么判未通过")
	}
}

// TestJudgeKeepsVerifyFailure 确认真正的验证失败原样透传，不被守卫覆盖。
//
// 顺序错了就会出现「测试明明挂了，却报成改动太大」——
// 排查时会被这条错误信息带到完全错误的方向。
func TestJudgeKeepsVerifyFailure(t *testing.T) {
	e := New(config.Config{RequireTests: true, MaxChangedFiles: 1})
	fail := verify.Result{OK: false, Stage: "test", Output: "--- FAIL: TestAdd"}

	got := e.judge(fail, workspace.ChangeStat{Files: 9}, false, 0)
	if got.Stage != "test" || got.Output != "--- FAIL: TestAdd" {
		t.Fatalf("验证失败应原样返回，实际 stage=%s output=%q", got.Stage, got.Output)
	}
}

// TestCostMicros 锁住「微元」这个口径。
//
// 单价按元/百万 token 报，乘 token 数正好是微元；顺手验证没配单价时为 0 而不是 NaN——
// NaN 一旦写进 bigint 列，MySQL 会直接报错，整次任务的落库全丢。
func TestCostMicros(t *testing.T) {
	e := New(config.Config{PriceInputPerM: 2, PriceOutputPerM: 8})
	// 1000*2 + 500*8 = 6000 微元 = 0.006 元
	if got := e.costMicros(1000, 500); got != 6000 {
		t.Fatalf("成本算错：期望 6000 微元，实际 %d", got)
	}
	if got := New(config.Config{}).costMicros(100, 100); got != 0 {
		t.Fatalf("没配单价时应为 0，实际 %d", got)
	}
}
