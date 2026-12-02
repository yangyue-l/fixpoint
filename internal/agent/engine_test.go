package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/verify"
	"github.com/liu/fixpoint/internal/workspace"
)

// initGitRepo 造一个带一次提交的最小仓库，供 Fix 建 worktree。
// 用空提交而不是写文件：避开 Windows 的 CRLF 与文件权限差异。
func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败: %v\n%s", args, err, out)
		}
	}
	return dir
}

// toolCallResponse 是第一次模型调用的响应：让 agent 先真正跑一个工具。
//
// 必须制造「已经动过手」的现场：模型第一次调用就失败时 steps 为 0，
// 那种情况本来就没有续跑价值，和这里要覆盖的场景不是一回事。
const toolCallResponse = `{
  "id": "chatcmpl-test",
  "object": "chat.completion",
  "created": 0,
  "model": "test-model",
  "choices": [{
    "index": 0,
    "message": {
      "role": "assistant",
      "content": "",
      "tool_calls": [{
        "id": "call_1",
        "type": "function",
        "function": {"name": "list_dir", "arguments": "{\"path\":\".\"}"}
      }]
    },
    "finish_reason": "tool_calls"
  }],
  "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
}`

// newFlakyModel 第一次返回工具调用，之后一律 500。
func newFlakyModel(t *testing.T) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, toolCallResponse)
			return
		}
		http.Error(w, `{"error":{"message":"upstream boom"}}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newTestEngine 用假模型端点组装引擎；tokenBudget 为 0 表示不设预算。
func newTestEngine(srv *httptest.Server, tokenBudget int) *Engine {
	return New(config.Config{
		BaseURL:       srv.URL,
		APIKey:        "test",
		Model:         "test-model",
		MaxIterations: 2,
		LLMTimeout:    5 * time.Second,
		VerifyTimeout: 30 * time.Second,
		TokenBudget:   tokenBudget,
	})
}

// trackWorktree 注册清理，并返回该任务对应的 worktree 路径。
func trackWorktree(t *testing.T, repo, workID string) string {
	t.Helper()
	dir := workspace.WorktreePath(workID)
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
		prune := exec.Command("git", "worktree", "prune")
		prune.Dir = repo
		_ = prune.Run()
	})
	return dir
}

// TestFixKeepsWorktreeOnAgentError 锁住 P0：模型中途报错、轮数用尽这类失败
// 也必须保留工作区，否则「再试一次」永远接不上上次的现场。
func TestFixKeepsWorktreeOnAgentError(t *testing.T) {
	repo := initGitRepo(t)
	workID := fmt.Sprintf("keep-%d", time.Now().UnixNano())
	dir := trackWorktree(t, repo, workID)

	_, err := newTestEngine(newFlakyModel(t), 0).Fix(context.Background(), repo, "修一个 bug", Options{
		WorkID:        workID,
		KeepOnFailure: true,
	})
	if err == nil {
		t.Fatal("模型第二次调用返回 500，Fix 应返回错误")
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("agent 中途报错时应保留工作区供续跑，实际已被删除: %v", statErr)
	}
}

// TestFixRemovesWorktreeWhenKeepDisabled 确认开关关掉时仍按原行为清理，
// 避免 P0 的修复把所有一次性入口的工作区都留下来。
func TestFixRemovesWorktreeWhenKeepDisabled(t *testing.T) {
	repo := initGitRepo(t)
	workID := fmt.Sprintf("drop-%d", time.Now().UnixNano())
	dir := trackWorktree(t, repo, workID)

	_, err := newTestEngine(newFlakyModel(t), 0).Fix(context.Background(), repo, "修一个 bug", Options{
		WorkID:        workID,
		KeepOnFailure: false,
	})
	if err == nil {
		t.Fatal("模型第二次调用返回 500，Fix 应返回错误")
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("KeepOnFailure=false 时应清理工作区，实际仍存在: %v", statErr)
	}
}

// stopResponse 是「模型直接收工」的响应，不带 usage。
const stopResponse = `{
  "id": "chatcmpl-test",
  "object": "chat.completion",
  "created": 0,
  "model": "test-model",
  "choices": [{
    "index": 0,
    "message": {"role": "assistant", "content": "已修复"},
    "finish_reason": "stop"
  }]
}`

// stopResponseWithUsage 同上，但网关回了 usage。
const stopResponseWithUsage = `{
  "id": "chatcmpl-test",
  "object": "chat.completion",
  "created": 0,
  "model": "test-model",
  "choices": [{
    "index": 0,
    "message": {"role": "assistant", "content": "已修复"},
    "finish_reason": "stop"
  }],
  "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
}`

// TestFixReportsUsageKnown 锁住「成本未知」这个语义：
// 网关不回 usage 时必须能看出来，否则 0 会被误读成「没花钱」，
// 配了 TokenBudget 也以为有上限。
func TestFixReportsUsageKnown(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		known  bool
		tokens int
	}{
		{name: "网关返回 usage", body: stopResponseWithUsage, known: true, tokens: 15},
		{name: "网关不返回 usage", body: stopResponse, known: false, tokens: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initGitRepo(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			workID := fmt.Sprintf("usage-%d", time.Now().UnixNano())
			trackWorktree(t, repo, workID)

			rep, err := newTestEngine(srv, 1000).Fix(context.Background(), repo, "修一个 bug", Options{
				WorkID: workID,
			})
			if err != nil {
				t.Fatalf("Fix 不应返回错误: %v", err)
			}
			if rep.UsageKnown != tc.known {
				t.Fatalf("UsageKnown=%v，期望 %v", rep.UsageKnown, tc.known)
			}
			if rep.TotalTokens != tc.tokens {
				t.Fatalf("TotalTokens=%d，期望 %d", rep.TotalTokens, tc.tokens)
			}
		})
	}
}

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
