// Package mcpserver 把 agent 内核包装成 MCP Server。
//
// 设计取舍：MCP 只暴露「任务级」能力（修 bug、跑验证），不暴露逐个工具。
// 原因是 MCP 客户端（Cursor / Claude Code）本身已经有文件读写能力，
// 再暴露一层 read_file/edit_file 只会让两边工具重名、让模型选错。
// 客户端要的是「我能修好这个仓库的 bug」这个动作，而不是「给我螺丝刀」。
package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/runner"
	"github.com/liu/fixpoint/internal/textutil"
	"github.com/liu/fixpoint/internal/verify"
)

const (
	serverName    = "fixpoint"
	serverVersion = "v0.1.0"
	maxDiffOutput = 20000
)

// Fixer 是 MCP 需要的执行能力。
//
// 故意收窄成接口而不是直接吃 *runner.Fixer：MCP 只该知道「能修、能验」，
// 不该知道锁和案例库长什么样。测试里也能塞个假实现，不必连真中间件。
type Fixer interface {
	Fix(ctx context.Context, req runner.Request) (*agent.Report, error)
	VerifyRepo(ctx context.Context, repo string) (verify.Result, error)
}

// FixInput 是 fix_bug 的入参，jsonschema tag 会直接生成客户端的工具描述。
type FixInput struct {
	Repo          string `json:"repo" jsonschema:"待修复的 Go 仓库绝对路径，必须是 git 仓库"`
	Problem       string `json:"problem" jsonschema:"问题描述：报错日志、失败的测试名，或 issue 正文"`
	MaxIterations int    `json:"max_iterations,omitempty" jsonschema:"最多交互轮数，默认 40，调大更可能修好但更慢"`
	AllowTestEdit bool   `json:"allow_test_edit,omitempty" jsonschema:"是否允许修改测试文件，默认 false；开启会让验证失去意义"`
}

// FixOutput 是 fix_bug 的返回结构。
type FixOutput struct {
	OK      bool   `json:"ok"`
	Stage   string `json:"stage"`
	Steps   int    `json:"steps"`
	Summary string `json:"summary"`
	Diff    string `json:"diff"`
	// BaseCommit 让客户端能把 diff 和自己的仓库对一下基线，
	// 而不是盲 apply 之后才发现上下文对不上。
	BaseCommit string `json:"base_commit,omitempty"`
	Elapsed    string `json:"elapsed"`
}

// VerifyInput 是 verify_repo 的入参。
type VerifyInput struct {
	Repo string `json:"repo" jsonschema:"要验证的 Go 仓库绝对路径"`
}

// VerifyOutput 是 verify_repo 的返回结构。
type VerifyOutput struct {
	OK      bool   `json:"ok"`
	Stage   string `json:"stage"`
	Output  string `json:"output"`
	Elapsed string `json:"elapsed"`
}

// New 构造注册好全部工具的 MCP Server。
func New(f Fixer) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name: "fix_bug",
		Description: "在隔离工作区中自动定位并修复 Go 项目的 bug。传入仓库路径与问题描述，" +
			"agent 会读代码、改代码、跑 go build/test 验证，最终返回补丁与验证结论。" +
			"原仓库不会被修改，所有改动都在临时 worktree 中完成。耗时可能从几十秒到数分钟。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in FixInput) (*mcp.CallToolResult, FixOutput, error) {
		return handleFixBug(ctx, f, in)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "verify_repo",
		Description: "只对 Go 仓库执行验证：go build ./... → go vet ./... → go test ./...，" +
			"返回第一个失败阶段的精简错误摘要。不修改任何文件。",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in VerifyInput) (*mcp.CallToolResult, VerifyOutput, error) {
		return handleVerify(ctx, f, in)
	})

	return s
}

func handleFixBug(ctx context.Context, f Fixer, in FixInput) (*mcp.CallToolResult, FixOutput, error) {
	if strings.TrimSpace(in.Repo) == "" || strings.TrimSpace(in.Problem) == "" {
		// 参数缺失属于调用方错误，走 error 通道让客户端看到明确提示
		return nil, FixOutput{}, fmt.Errorf("repo 与 problem 均为必填")
	}

	// 走和 HTTP / CLI 同一条执行路径：仓库锁 + 历史案例召回都在里面。
	// 少了这层，编辑器里的 MCP 调用会和后台 worker 同时改一个仓库。
	rep, err := f.Fix(ctx, runner.Request{
		Repo:          in.Repo,
		Problem:       in.Problem,
		MaxIterations: in.MaxIterations,
		AllowTestEdit: in.AllowTestEdit,
		CaseID:        runner.NewCaseID("mcp"),
	})
	if err != nil {
		return nil, FixOutput{}, err
	}

	// 注意：修复失败不算工具调用错误，要作为正常结果返回，
	// 让模型读到「为什么没修好」再决定下一步，而不是让整个调用报错。
	return nil, FixOutput{
		OK:         rep.OK,
		Stage:      rep.Verify.Stage,
		Steps:      rep.Steps,
		Summary:    rep.Summary,
		Diff:       clip(rep.Diff, maxDiffOutput),
		BaseCommit: rep.BaseCommit,
		Elapsed:    rep.Elapsed.Round(time.Millisecond).String(),
	}, nil
}

func handleVerify(ctx context.Context, f Fixer, in VerifyInput) (*mcp.CallToolResult, VerifyOutput, error) {
	if strings.TrimSpace(in.Repo) == "" {
		return nil, VerifyOutput{}, fmt.Errorf("repo 为必填")
	}
	res, err := f.VerifyRepo(ctx, in.Repo)
	if err != nil {
		return nil, VerifyOutput{}, err
	}
	out := VerifyOutput{
		OK:      res.OK,
		Stage:   res.Stage,
		Output:  res.Output,
		Elapsed: res.Elapsed.Round(time.Millisecond).String(),
	}
	return nil, out, nil
}

// clip 截断 diff，避免一次响应把 MCP 客户端撑爆。
// 按字节限长但不切断 UTF-8 字符——diff 里带中文注释时硬切会产出乱码。
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return textutil.Cut(s, max) + fmt.Sprintf("\n...（diff 已截断，原始长度 %d 字节）", len(s))
}
