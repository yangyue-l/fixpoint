package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/tools"
	"github.com/liu/codebug/internal/verify"
	"github.com/liu/codebug/internal/workspace"
)

// Options 是单次修复任务的覆盖参数。
type Options struct {
	AllowTestEdit bool
	MaxIterations int
	// Hints 是召回的历史相似案例，注入 prompt 作为参考。
	// 空切片表示案例库未启用，或没召回到足够相似的案例。
	Hints []Hint
	// OnEvent 是执行过程的实时回调，SSE 推流和审计落库都靠它。
	// 必须是并发安全的：它在 agent 循环里被同一 goroutine 顺序调用。
	OnEvent func(Event)
}

// Hint 是一条历史修复案例的摘要。
//
// 只带「问题 + 结论 + 补丁」三样：agent 需要的是思路，不是整段历史。
// 塞多了只会挤占上下文，还容易诱导它照抄别的仓库的补丁。
type Hint struct {
	Problem string
	Summary string
	Diff    string
	Score   float32
}

// Event 是 agent 执行过程中的一个可观测节点。
type Event struct {
	Seq     int    `json:"seq"`
	Kind    string `json:"kind"` // think / tool_call / tool_result
	Tool    string `json:"tool,omitempty"`
	Content string `json:"content,omitempty"`
}

// Report 是一次修复任务的完整产出。
type Report struct {
	OK      bool          `json:"ok"`
	Steps   int           `json:"steps"`
	Summary string        `json:"summary"`
	Diff    string        `json:"diff"`
	Verify  verify.Result `json:"verify"`
	Elapsed time.Duration `json:"-"`
}

// Engine 持有模型配置，每次任务现场组装 agent。
//
// 设计取舍：不为 Engine 缓存 agent 实例。因为工具集绑定在具体工作区路径上，
// 而工作区是每任务新建的——缓存 agent 就得做可变状态共享，
// 那点组装开销远不值得换来一个并发安全的坑。
type Engine struct {
	cfg config.Config
}

// New 构造引擎。
func New(cfg config.Config) *Engine {
	return &Engine{cfg: cfg}
}

// Model 返回当前使用的模型名，供 CLI 展示。
func (e *Engine) Model() string { return e.cfg.Model }

// Fix 在隔离工作区中完成一次「定位 → 改写 → 验证」的闭环。
//
// 关键点：返回的 OK 来自 verify 的真实结果，而不是模型的自我汇报。
func (e *Engine) Fix(ctx context.Context, repoRoot, problem string, opts Options) (*Report, error) {
	start := time.Now()

	ws, err := workspace.Open(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	// 清理必须用独立的 context：业务 ctx 往往已经超时/取消，那时就删不掉 worktree 了
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ws.Close(cleanCtx)
	}()

	maxIter := opts.MaxIterations
	if maxIter <= 0 {
		maxIter = e.cfg.MaxIterations
	}

	ag, err := e.buildAgent(ctx, ws.Dir(), maxIter, opts.AllowTestEdit)
	if err != nil {
		return nil, err
	}
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: ag})

	steps := 0
	var summary strings.Builder

	emit := func(ev Event) {
		if opts.OnEvent == nil {
			return
		}
		stepsSeq := steps
		ev.Seq = stepsSeq
		opts.OnEvent(ev)
	}

	iter := runner.Query(ctx, buildUserPrompt(problem, opts.Hints))
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			return nil, fmt.Errorf("agent 执行中断: %w", ev.Err)
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}
		mv := ev.Output.MessageOutput
		msg, err := mv.GetMessage()
		if err != nil || msg == nil {
			continue
		}
		switch mv.Role {
		case schema.Assistant:
			steps++
			if len(msg.ToolCalls) > 0 {
				for _, tc := range msg.ToolCalls {
					emit(Event{Kind: "tool_call", Tool: tc.Function.Name, Content: clip(tc.Function.Arguments, 600)})
				}
			}
			if text := strings.TrimSpace(msg.Content); text != "" {
				emit(Event{Kind: "think", Content: clip(text, 1200)})
				// 只保留最后一段表述，中间过程对结论没用
				summary.Reset()
				summary.WriteString(text)
			}
		case schema.Tool:
			emit(Event{Kind: "tool_result", Tool: mv.ToolName, Content: clip(msg.Content, 800)})
		}
	}

	// 最终判定权在这里，不在模型手里
	judgeCtx := context.WithoutCancel(ctx)
	res := verify.Run(judgeCtx, ws.Dir(), e.cfg.VerifyTimeout)
	diff, diffErr := ws.Diff(judgeCtx)
	if diffErr != nil {
		diff = fmt.Sprintf("(获取 diff 失败: %v)", diffErr)
	}

	return &Report{
		OK:      res.OK,
		Steps:   steps,
		Summary: strings.TrimSpace(summary.String()),
		Diff:    diff,
		Verify:  res,
		Elapsed: time.Since(start),
	}, nil
}

// VerifyRepo 只做验证，不修改任何文件，因此直接在原仓库执行，不建 worktree。
func (e *Engine) VerifyRepo(ctx context.Context, repoRoot string) (verify.Result, error) {
	root, err := workspace.Abs(repoRoot)
	if err != nil {
		return verify.Result{}, err
	}
	return verify.Run(ctx, root, e.cfg.VerifyTimeout), nil
}

// buildAgent 现场组装 eino ADK agent。
func (e *Engine) buildAgent(ctx context.Context, workDir string, maxIter int, allowTestEdit bool) (adk.Agent, error) {
	cm, err := openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL: e.cfg.BaseURL,
		APIKey:  e.cfg.APIKey,
		Model:   e.cfg.Model,
		Timeout: e.cfg.LLMTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化模型失败: %w", err)
	}

	ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          "bug-fixer",
		Description:   "在隔离工作区中定位并修复 Go 项目的 bug",
		Instruction:   systemPrompt,
		Model:         cm,
		MaxIterations: maxIter,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: tools.Build(workDir, tools.Options{AllowTestEdit: allowTestEdit}),
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("创建 agent 失败: %w", err)
	}
	return ag, nil
}

func buildUserPrompt(problem string, hints []Hint) string {
	var sb strings.Builder
	sb.WriteString("请修复下面这个问题。当前工作目录就是待修复的仓库根目录。\n\n")
	sb.WriteString("## 问题描述\n")
	sb.WriteString(strings.TrimSpace(problem))
	sb.WriteString("\n\n")

	if len(hints) > 0 {
		sb.WriteString("## 历史相似案例（仅供参照）\n")
		sb.WriteString("下面这些是以前修好的类似问题，可能来自**别的仓库**。\n")
		sb.WriteString("可以参考定位思路，但不要照抄补丁——仓库不同、代码不同，照抄必然错。\n")
		sb.WriteString("动手前必须自己读一遍当前代码确认。\n\n")
		for i, h := range hints {
			fmt.Fprintf(&sb, "### 案例 %d（相似度 %.2f）\n", i+1, h.Score)
			sb.WriteString("问题：" + clip(strings.TrimSpace(h.Problem), 400) + "\n\n")
			if s := strings.TrimSpace(h.Summary); s != "" {
				sb.WriteString("当时的结论：" + clip(s, 400) + "\n\n")
			}
			if d := strings.TrimSpace(h.Diff); d != "" {
				sb.WriteString("当时的补丁：\n```diff\n" + clip(d, 1200) + "\n```\n\n")
			}
		}
	}

	sb.WriteString("## 验收要求\n")
	sb.WriteString("- go build ./... 通过\n")
	sb.WriteString("- go test ./... 通过\n")
	sb.WriteString("- 只改业务代码，不要动测试文件\n")
	return sb.String()
}

// clip 截断单个事件内容，避免一次工具输出就把 SSE 流和数据库撑爆。
//
// 按字节截断时往回退到 UTF-8 字符边界：硬切会产出非法 UTF-8，
// 而那段内容会原样发给模型或写进 SSE——乱码既浪费 token，也可能被当成代码。
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "...(已截断)"
}
