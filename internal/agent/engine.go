package agent

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/textutil"
	"github.com/liu/fixpoint/internal/tools"
	"github.com/liu/fixpoint/internal/verify"
	"github.com/liu/fixpoint/internal/workspace"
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

	// WorkID 是工作区目录的命名依据，为空则用随机目录。
	//
	// 有固定名字才谈得上续跑：失败后工作区被保留，下一次尝试凭同一个
	// id 就能找回来。CLI / 评估不需要续跑，传空即可。
	WorkID string
	// ResumeDir 非空时优先复用该工作区；复不上（已被清理）则回落到新建。
	ResumeDir string
	// KeepOnFailure 表示验证未通过时保留工作区，供下一次续跑接上。
	// 只有会有人点「再试一次」的入口才该打开它——CLI 与评估打开只会留垃圾。
	KeepOnFailure bool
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
	// ID 是这条事件落库后的 task_step 主键，SSE 用它做去重。
	//
	// Seq 是「第几轮」，同一轮的多个工具调用/结果共享同一个 Seq，
	// 不能拿来当唯一标识；控制事件（done/error）不落库，ID 为 0。
	ID      int64  `json:"id,omitempty"`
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

	// BaseCommit 是这份补丁所基于的提交。
	//
	// 它让 diff 从「一段文本」变成「一个可验证的变更」：调用方据此判断
	// 补丁还能不能打上，也据此说清改动发生在哪个版本之上。
	BaseCommit string `json:"base_commit"`

	// Resumed 表示这次是在上一次失败留下的工作区里继续，而不是从 HEAD 重开。
	// 它是「续跑真的接上了」与「续跑退化成重跑」的唯一区分依据。
	Resumed bool `json:"resumed"`

	// Change 是补丁规模，同时充当「可信度」证据：
	// 改动越大，这个「通过」越可能只是碰巧没被现有用例覆盖到。
	Change workspace.ChangeStat `json:"change"`

	// 用量与成本。某些 OpenAI 兼容网关不回 usage，此时三项都是 0（表示未知）。
	PromptTokens     int   `json:"prompt_tokens"`
	CompletionTokens int   `json:"completion_tokens"`
	TotalTokens      int   `json:"total_tokens"`
	CostMicros       int64 `json:"cost_micros"`

	// UsageKnown 表示网关是否真的返回了用量。
	//
	// 没有它，调用方无法区分「这次几乎没花 token」和「网关根本没报」；
	// 更糟的是 TokenBudget 会因此静默失效——预算守卫看着在，实际永远不会触发。
	UsageKnown bool `json:"usage_known"`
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

	ws, resumed, err := e.openWorkspace(ctx, repoRoot, opts)
	if err != nil {
		return nil, err
	}
	// 失败现场默认保留（只要调用方要），成功或调用方取消时再删。
	//
	// 不能只在验证失败后赋值：模型报错、轮数用尽也是失败，而那条路径
	// 恰恰最需要续跑——只在末尾赋值会让 defer 把现场删掉，下一次只能从
	// HEAD 重来。steps 用来排除「模型都没起来」的空目录。
	keepWorktree := opts.KeepOnFailure
	steps := 0
	defer func() {
		if keepWorktree && steps > 0 && ctx.Err() == nil {
			log.Printf("本次未成功，保留工作区 %s 供续跑", ws.Dir())
			return
		}
		// 清理必须用独立的 context：业务 ctx 往往已经超时/取消，那时就删不掉 worktree 了。
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ws.Close(cleanCtx)
	}()

	maxIter := opts.MaxIterations
	if maxIter <= 0 {
		maxIter = e.cfg.MaxIterations
	}

	// 预算烧完时要能叫停 agent：ADK 的迭代器只认 context，
	// 光 break 出循环会让它背后的 goroutine 一直挂着等消息。
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()

	ag, err := e.buildAgent(runCtx, ws.Dir(), maxIter, opts.AllowTestEdit)
	if err != nil {
		return nil, err
	}
	runner := adk.NewRunner(runCtx, adk.RunnerConfig{Agent: ag})

	var summary strings.Builder
	var promptTokens, completionTokens int
	usageSeen := false // 至少有一条模型响应带了 usage，预算才谈得上生效
	budgetHit := false

	emit := func(ev Event) {
		if opts.OnEvent == nil {
			return
		}
		stepsSeq := steps
		ev.Seq = stepsSeq
		opts.OnEvent(ev)
	}

	iter := runner.Query(runCtx, buildUserPrompt(problem, opts.Hints))
loop:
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
			if u := usageOf(msg); u != nil {
				usageSeen = true
				promptTokens += u.PromptTokens
				completionTokens += u.CompletionTokens
			}
			if len(msg.ToolCalls) > 0 {
				for _, tc := range msg.ToolCalls {
					emit(Event{Kind: "tool_call", Tool: tc.Function.Name, Content: clip(tc.Function.Arguments, 600)})
				}
			}
			if text := strings.TrimSpace(msg.Content); text != "" {
				emit(Event{Kind: "think", Content: clip(text, 1200)})
				// 只保留最后一段表述，中间过程对结论没用
				summary.Reset()
				_, _ = summary.WriteString(text)
			}
			// 预算检查放在每轮末尾：刚花掉一笔，才知道还能不能继续。
			// 用 >= 而不是 >：等于上限时再跑一轮必然超支。
			if e.cfg.TokenBudget > 0 && promptTokens+completionTokens >= e.cfg.TokenBudget {
				budgetHit = true
				stopRun()
				break loop
			}
		case schema.Tool:
			emit(Event{Kind: "tool_result", Tool: mv.ToolName, Content: clip(msg.Content, 800)})
		}
	}

	// 最终判定权在这里，不在模型手里
	judgeCtx := context.WithoutCancel(ctx)
	res := verify.Run(judgeCtx, ws.Dir(), e.cfg.VerifyTimeout)

	// 改动规模：既是报告内容，也是「这次通过可不可信」的判据。
	// 统计失败不判死任务——它只影响守卫能否生效，不该让一次真的修好的结果作废。
	st, statErr := ws.Stat(judgeCtx)
	if statErr != nil {
		log.Printf("统计改动规模失败（范围守卫本次不生效）: %v", statErr)
	}

	diff, diffErr := ws.Diff(judgeCtx)
	if diffErr != nil {
		diff = fmt.Sprintf("(获取 diff 失败: %v)", diffErr)
	}

	totalTokens := promptTokens + completionTokens
	res = e.judge(res, st, budgetHit, totalTokens)

	// 预算配了但网关一条 usage 都没给：守卫其实没生效。必须显式告警，
	// 否则「配了 TokenBudget」会给人一种有成本上限的错觉。
	if e.cfg.TokenBudget > 0 && steps > 0 && !usageSeen {
		log.Printf("[%s] 网关未返回 usage，TokenBudget=%d 本次无法生效（成本与 token 均为未知）",
			e.cfg.InstanceID, e.cfg.TokenBudget)
	}

	// 成功就删；失败保留（defer 里统一打日志，错误返回路径也走这里）。
	// 失败的现场比成功的更值钱：成功的现场删掉只损失一次复现机会，
	// 失败的现场删掉就等于把「为什么没修好」连同改了一半的代码一起扔掉，
	// 下一次续跑只能从 HEAD 重来。
	keepWorktree = opts.KeepOnFailure && !res.OK

	return &Report{
		OK:               res.OK,
		Steps:            steps,
		Summary:          strings.TrimSpace(summary.String()),
		Diff:             diff,
		BaseCommit:       ws.Head(),
		Resumed:          resumed,
		Verify:           res,
		Elapsed:          time.Since(start),
		Change:           st,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      totalTokens,
		CostMicros:       e.costMicros(promptTokens, completionTokens),
		UsageKnown:       usageSeen,
	}, nil
}

// judge 在验证结果之上再叠一层「这个结果可信吗」。
//
// go test 全绿只证明「现有用例没被破坏」，证明不了「bug 真修好了」。
// 三种情况必须单独标出来，否则它们会混进成功率里冒充成功：
//   - 预算烧完了，任务其实没跑完；
//   - 仓库一个测试都没有，验证强度只有编译级；
//   - 补丁大到没人能 review，多半是没定位到病根、在到处试。
//
// 顺序有意为之：先看「跑没跑完」，再看「验证硬不硬」，最后看「改动合不合理」——
// 前面一条成立时，后面两条都没有意义。
func (e *Engine) judge(res verify.Result, st workspace.ChangeStat, budget bool, tokens int) verify.Result {
	switch {
	case budget:
		return verdict(res, "budget", fmt.Sprintf(
			"token 预算已用尽（已用 %d，上限 %d），本次修复未完成", tokens, e.cfg.TokenBudget))
	case !res.OK:
		return res
	case e.cfg.RequireTests && res.TestsRun == 0:
		return verdict(res, "notests",
			"仓库没有可执行的测试用例，无法确认修复有效（已开启 REQUIRE_TESTS）")
	case e.cfg.MaxChangedFiles > 0 && st.Files > e.cfg.MaxChangedFiles:
		return verdict(res, "scope", fmt.Sprintf(
			"改动涉及 %d 个文件，超过上限 %d，视为定位不准", st.Files, e.cfg.MaxChangedFiles))
	case e.cfg.MaxChangedLines > 0 && st.Lines() > e.cfg.MaxChangedLines:
		return verdict(res, "scope", fmt.Sprintf(
			"改动 %d 行，超过上限 %d，视为定位不准", st.Lines(), e.cfg.MaxChangedLines))
	}
	return res
}

// verdict 把一次「验证通过」改判为「判据不满足」，并保留用例数等现场信息——
// 后面看统计的人需要知道它当时到底跑了几条断言。
func verdict(orig verify.Result, stage, msg string) verify.Result {
	orig.OK = false
	orig.Stage = stage
	orig.Output = msg
	return orig
}

// usageOf 取出模型响应的用量。网关不回 usage 时返回 nil。
//
// 不能只判断 Usage == nil：go-openai 的 Usage 是值类型，网关不返回时
// eino-ext 传进来的仍然是一个全 0 的结构体。全 0 对真实调用不可能成立
// （至少 system prompt 就会占 token），所以把它同样视为「没有用量」。
func usageOf(msg *schema.Message) *schema.TokenUsage {
	if msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return nil
	}
	u := msg.ResponseMeta.Usage
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 {
		return nil
	}
	return u
}

// costMicros 把用量折算成「微元」（1 元 = 1,000,000 微元）。
//
// 单价按「元 / 百万 token」报，乘上 token 数正好就是微元，不用再除。
// 存整数是为了能进 MySQL 做 SUM / AVG：浮点数累加几十万次会飘，
// 而「这个月修复花了多少钱」这种问题必须能一眼答上来。
func (e *Engine) costMicros(prompt, completion int) int64 {
	v := float64(prompt)*e.cfg.PriceInputPerM + float64(completion)*e.cfg.PriceOutputPerM
	return int64(math.Round(v))
}

// VerifyRepo 只做验证，不修改任何文件，因此直接在原仓库执行，不建 worktree。
func (e *Engine) VerifyRepo(ctx context.Context, repoRoot string) (verify.Result, error) {
	root, err := workspace.Abs(repoRoot)
	if err != nil {
		return verify.Result{}, err
	}
	return verify.Run(ctx, root, e.cfg.VerifyTimeout), nil
}

// openWorkspace 按需复用或新建工作区，第二个返回值表示「是否接上了上一次的现场」。
//
// 复用失败不报错，而是回落到新建：续跑的工作区可能已经被 sweep 清掉，
// 或者被人工删了。这时候从 HEAD 重来一遍远好过让用户收到一个他处理不了的
// 错误——代价只是多花一轮的时间，而报错意味着这次续跑彻底作废。
func (e *Engine) openWorkspace(ctx context.Context, repoRoot string, opts Options) (*workspace.Workspace, bool, error) {
	if opts.ResumeDir != "" {
		ws, err := workspace.Resume(ctx, repoRoot, opts.ResumeDir)
		if err == nil {
			return ws, true, nil
		}
		log.Printf("复用工作区失败，改为从 HEAD 重新开始: %v", err)
	}
	ws, err := workspace.OpenID(ctx, repoRoot, opts.WorkID)
	return ws, false, err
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
	_, _ = sb.WriteString("请修复下面这个问题。当前工作目录就是待修复的仓库根目录。\n\n")
	_, _ = sb.WriteString("## 问题描述\n")
	_, _ = sb.WriteString(strings.TrimSpace(problem))
	_, _ = sb.WriteString("\n\n")

	if len(hints) > 0 {
		_, _ = sb.WriteString("## 历史相似案例（仅供参照）\n")
		_, _ = sb.WriteString("下面这些是以前修好的类似问题，可能来自**别的仓库**。\n")
		_, _ = sb.WriteString("可以参考定位思路，但不要照抄补丁——仓库不同、代码不同，照抄必然错。\n")
		_, _ = sb.WriteString("动手前必须自己读一遍当前代码确认。\n\n")
		for i, h := range hints {
			_, _ = fmt.Fprintf(&sb, "### 案例 %d（相似度 %.2f）\n", i+1, h.Score)
			_, _ = sb.WriteString("问题：" + clip(strings.TrimSpace(h.Problem), 400) + "\n\n")
			if s := strings.TrimSpace(h.Summary); s != "" {
				_, _ = sb.WriteString("当时的结论：" + clip(s, 400) + "\n\n")
			}
			if d := strings.TrimSpace(h.Diff); d != "" {
				_, _ = sb.WriteString("当时的补丁：\n```diff\n" + clip(d, 1200) + "\n```\n\n")
			}
		}
	}

	_, _ = sb.WriteString("## 验收要求\n")
	_, _ = sb.WriteString("- go build ./... 通过\n")
	_, _ = sb.WriteString("- go test ./... 通过\n")
	_, _ = sb.WriteString("- 只改业务代码，不要动测试文件\n")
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
	return textutil.Cut(s, max) + "...(已截断)"
}
