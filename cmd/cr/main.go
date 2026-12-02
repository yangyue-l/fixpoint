// Command cr 是 fixpoint 的命令行客户端。
//
// 它和 HTTP 服务、MCP Server 共用同一个执行内核（runner.Fixer）：
// 同样的仓库锁、同样的历史案例召回、同样的验证判定。
// 区别只在入口形态——MCP 给 AI 编辑器用，CLI 给人用，也方便脚本化与压测。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/app"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/runner"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	config.LoadDotEnv(".env") // 本地凭据只放 .env，不入库
	cfg, err := config.Load()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "错误：加载配置失败: %v\n", err)
		os.Exit(2)
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "错误：未设置 OPENAI_API_KEY")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	k := app.BuildKernel(ctx, cfg)

	code := 0
	switch os.Args[1] {
	case "fix":
		code = runFix(ctx, k.Fixer, os.Args[2:])
	case "verify":
		code = runVerify(ctx, k.Fixer, os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		_, _ = fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", os.Args[1])
		usage()
		code = 2
	}

	// 必须在 os.Exit 之前显式关闭：os.Exit 不跑 defer，
	// 而 Close 会把案例库的异步写队列排空——否则 CLI 修好的案例就白修了。
	k.Close()
	os.Exit(code)
}

func runFix(ctx context.Context, fixer *runner.Fixer, args []string) int {
	fs := flag.NewFlagSet("fix", flag.ExitOnError)
	repo := fs.String("repo", ".", "待修复仓库路径")
	problem := fs.String("problem", "", "问题描述：报错日志 / 失败测试名 / issue 正文")
	maxIter := fs.Int("max-iter", 0, "最大交互轮数，0 表示用默认值")
	allowTestEdit := fs.Bool("allow-test-edit", false, "允许修改测试文件（默认禁止，会让验证失去意义）")
	_ = fs.Parse(args)

	if strings.TrimSpace(*problem) == "" {
		_, _ = fmt.Fprintln(os.Stderr, "错误：-problem 必填")
		return 2
	}

	fmt.Printf("正在修复 %s\n模型: %s\n\n", *repo, fixer.Model())

	rep, err := fixer.Fix(ctx, runner.Request{
		Repo:          *repo,
		Problem:       *problem,
		MaxIterations: *maxIter,
		AllowTestEdit: *allowTestEdit,
		CaseID:        runner.NewCaseID("cli"),
		// 进度写 stderr：stdout 留给结论和 diff，方便 `cr fix ... > patch.diff` 这类用法
		OnEvent: progress,
	})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "执行失败: %v\n", err)
		return 1
	}

	fmt.Println("── 结论 ─────────────────────────────")
	if rep.OK {
		fmt.Println("状态：修复成功（build / vet / test 全部通过）")
	} else {
		fmt.Printf("状态：未通过（卡在 %s 阶段）\n", rep.Verify.Stage)
	}
	fmt.Printf("轮次：%d    耗时：%s\n", rep.Steps, rep.Elapsed.Round(100e6))
	// 基线一并打出来：有了它这份 diff 才是可核对的——apply 之前先看
	// 一眼当前 HEAD 对不对得上，比事后对着冲突猜要省事得多。
	if rep.BaseCommit != "" {
		fmt.Printf("基线：%s\n", shortSHA(rep.BaseCommit))
	}
	printQuality(rep)

	if rep.Summary != "" {
		fmt.Println("\n── 模型说明 ─────────────────────────")
		fmt.Println(rep.Summary)
	}

	if strings.TrimSpace(rep.Diff) == "" {
		fmt.Println("\n── 改动 ─────────────────────────────")
		fmt.Println("(无改动)")
	} else {
		fmt.Println("\n── 改动 ─────────────────────────────")
		fmt.Println(rep.Diff)
	}

	// 补丁只有能打回仓库才算闭环。CLI 不替用户做这个动作（改哪个分支、
	// 要不要提交都是人的决定），但至少要说清下一步怎么走。
	if rep.OK && strings.TrimSpace(rep.Diff) != "" {
		_, _ = fmt.Fprintf(os.Stderr, "\n应用补丁：git apply --ignore-whitespace <文件>（先确认 HEAD 仍是 %s）\n",
			shortSHA(rep.BaseCommit))
	}

	if !rep.OK && rep.Verify.Output != "" {
		fmt.Println("\n── 验证输出 ─────────────────────────")
		fmt.Println(rep.Verify.Output)
	}

	if rep.OK {
		return 0
	}
	return 1
}

func runVerify(ctx context.Context, fixer *runner.Fixer, args []string) int {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	repo := fs.String("repo", ".", "待验证仓库路径")
	_ = fs.Parse(args)

	res, err := fixer.VerifyRepo(ctx, *repo)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "验证失败: %v\n", err)
		return 1
	}
	if res.OK {
		fmt.Printf("通过（%s）\n", res.Elapsed.Round(100e6))
		return 0
	}
	fmt.Printf("未通过：卡在 %s（%s）\n%s\n", res.Stage, res.Elapsed.Round(100e6), res.Output)
	return 1
}

// shortSHA 取提交号前 8 位：既够区分，也能一眼读完。
func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// printQuality 打印「这次通过有多硬、花了多少钱」。
//
// 单说「修复成功」是不够的：一个零测试的仓库编译过就算成功，
// 那和跑完几十条断言的修复不是一个东西。把用例数、改动规模和用量
// 一起摆出来，才算是把结论交代清楚。
func printQuality(rep *agent.Report) {
	tests := fmt.Sprintf("%d 个用例通过", rep.Verify.TestsRun)
	if rep.Verify.TestsRun == 0 {
		tests = "无测试用例（仅编译级通过）"
	}
	fmt.Printf("验证：%s    改动：%d 文件 / %d 行\n", tests, rep.Change.Files, rep.Change.Lines())
	if rep.TotalTokens > 0 {
		fmt.Printf("用量：%d tokens（输入 %d / 输出 %d）", rep.TotalTokens, rep.PromptTokens, rep.CompletionTokens)
		if rep.CostMicros > 0 {
			fmt.Printf("    成本：%s 元", formatCost(rep.CostMicros))
		}
		fmt.Println()
	}
	if !rep.OK && rep.Verify.Stage != "" {
		fmt.Printf("判据：%s\n", rep.Verify.Stage)
	}
}

// formatCost 把微元折成元，保留四位小数。
//
// 存整数是为了能聚合，展示时必须还原成元——「6000 微元」没人看得懂。
func formatCost(micros int64) string {
	return fmt.Sprintf("%.4f", float64(micros)/1e6)
}

// progress 把执行过程打到 stderr。
//
// 只打「调了什么工具」和「召回到什么」：模型的原话（think）动辄上千字，
// 全打到终端只会把真正有用的结论冲走。
func progress(ev agent.Event) {
	switch ev.Kind {
	case "hint":
		_, _ = fmt.Fprintf(os.Stderr, "  · %s\n", ev.Content)
	case "tool_call":
		_, _ = fmt.Fprintf(os.Stderr, "  · %-10s %s\n", ev.Tool, oneLine(ev.Content, 90))
	}
}

// oneLine 把多行参数压成一行，避免一条工具调用刷屏十几行。
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func usage() {
	_, _ = fmt.Fprint(os.Stderr, `fixpoint —— 自动定位并修复 Go 项目 bug

用法:
  cr fix    -repo <路径> -problem "<问题描述>" [-max-iter 40] [-allow-test-edit]
  cr verify -repo <路径>

环境变量:
  OPENAI_API_KEY    模型密钥（必填）
  OPENAI_BASE_URL   OpenAI 兼容端点，默认 https://api.deepseek.com/v1
  OPENAI_MODEL      模型名，默认 deepseek-chat
  AGENT_MAX_ITERATIONS  ReAct 轮数上限，默认 40
  REDIS_ADDR        配置后与 HTTP 服务、MCP 共用仓库锁（不配则仅进程内互斥）
  MILVUS_ADDR       配置后读写历史案例库，与 HTTP 任务共享召回

说明:
  所有改动都在临时 git worktree 中进行，原仓库不会被触碰。
  修复成功会自动存进案例库，下次 HTTP 任务能召回它。
`)
}
