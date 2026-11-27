// Command cr 是 codebug 的命令行客户端。
//
// 它和 MCP Server 共用同一个 agent 内核，区别只是入口形态：
// MCP 给 AI 编辑器用，CLI 给人用，也方便脚本化与压测。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/config"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	config.LoadDotEnv(".env") // 本地凭据只放 .env，不入库
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：未设置 OPENAI_API_KEY")
		os.Exit(2)
	}
	engine := agent.New(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch os.Args[1] {
	case "fix":
		os.Exit(runFix(ctx, engine, os.Args[2:]))
	case "verify":
		os.Exit(runVerify(ctx, engine, os.Args[2:]))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func runFix(ctx context.Context, engine *agent.Engine, args []string) int {
	fs := flag.NewFlagSet("fix", flag.ExitOnError)
	repo := fs.String("repo", ".", "待修复仓库路径")
	problem := fs.String("problem", "", "问题描述：报错日志 / 失败测试名 / issue 正文")
	maxIter := fs.Int("max-iter", 0, "最大交互轮数，0 表示用默认值")
	allowTestEdit := fs.Bool("allow-test-edit", false, "允许修改测试文件（默认禁止，会让验证失去意义）")
	_ = fs.Parse(args)

	if strings.TrimSpace(*problem) == "" {
		fmt.Fprintln(os.Stderr, "错误：-problem 必填")
		return 2
	}

	fmt.Printf("正在修复 %s\n模型: %s\n\n", *repo, engine.Model())

	rep, err := engine.Fix(ctx, *repo, *problem, agent.Options{
		MaxIterations: *maxIter,
		AllowTestEdit: *allowTestEdit,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "执行失败: %v\n", err)
		return 1
	}

	fmt.Println("── 结论 ─────────────────────────────")
	if rep.OK {
		fmt.Println("状态：修复成功（build / vet / test 全部通过）")
	} else {
		fmt.Printf("状态：未通过（卡在 %s 阶段）\n", rep.Verify.Stage)
	}
	fmt.Printf("轮次：%d    耗时：%s\n", rep.Steps, rep.Elapsed.Round(100e6))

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

	if !rep.OK && rep.Verify.Output != "" {
		fmt.Println("\n── 验证输出 ─────────────────────────")
		fmt.Println(rep.Verify.Output)
	}

	if rep.OK {
		return 0
	}
	return 1
}

func runVerify(ctx context.Context, engine *agent.Engine, args []string) int {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	repo := fs.String("repo", ".", "待验证仓库路径")
	_ = fs.Parse(args)

	res, err := engine.VerifyRepo(ctx, *repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "验证失败: %v\n", err)
		return 1
	}
	if res.OK {
		fmt.Printf("通过（%s）\n", res.Elapsed.Round(100e6))
		return 0
	}
	fmt.Printf("未通过：卡在 %s（%s）\n%s\n", res.Stage, res.Elapsed.Round(100e6), res.Output)
	return 1
}

func usage() {
	fmt.Fprint(os.Stderr, `codebug —— 自动定位并修复 Go 项目 bug

用法:
  cr fix    -repo <路径> -problem "<问题描述>" [-max-iter 40] [-allow-test-edit]
  cr verify -repo <路径>

环境变量:
  OPENAI_API_KEY    模型密钥（必填）
  OPENAI_BASE_URL   OpenAI 兼容端点，默认 https://api.deepseek.com/v1
  OPENAI_MODEL      模型名，默认 deepseek-chat
  AGENT_MAX_ITERATIONS  ReAct 轮数上限，默认 40

说明:
  所有改动都在临时 git worktree 中进行，原仓库不会被触碰。
`)
}
