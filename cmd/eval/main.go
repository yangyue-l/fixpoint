// Command eval 跑一组「已知 bug」的用例，输出成功率、平均轮数、耗时与成本。
//
// 为什么需要它：这个项目最容易被追问的一句话是「它能修 bug 吗」。
// 单次演示只能证明「有一次修好了」；成功率、平均轮数、单次成本
// 只有跑完一整组固定的题目才能回答，也只有这样改了 prompt 之后
// 才能说清「是变好了还是变差了」。
//
// 两个刻意的设计：
//  1. 每个用例复制到临时目录再 git init，原目录保持干净——
//     否则父仓库会把用例里的 .git 当成子模块收进索引，提交历史立刻变脏。
//  2. 不传 CaseID，即不写案例库。评估必须是一次性、可重复的：
//     如果第二次跑能召回第一次的答案，测出来的就不是模型能力，是缓存。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/runner"
)

func main() {
	config.LoadDotEnv(".env")
	cfg, err := config.Load()
	if err != nil {
		fatal("加载配置失败: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		fatal("未设置 OPENAI_API_KEY（或 .env 里没有）: %v", err)
	}

	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	dir := fs.String("cases", filepath.Join("eval", "cases"), "用例根目录（每个子目录一个用例）")
	only := fs.String("only", "", "只跑名字包含该子串的用例")
	repeat := fs.Int("repeat", 1, "每个用例重复跑几次")
	timeout := fs.Duration("timeout", 10*time.Minute, "单个用例的超时")
	maxIter := fs.Int("max-iter", 0, "最大交互轮数，0 表示用配置默认值")
	jsonOut := fs.String("json", "", "把明细写到该文件（便于跨版本对比）")
	_ = fs.Parse(os.Args[1:])

	caseDirs, err := findCases(*dir, *only)
	if err != nil {
		fatal("%v", err)
	}
	if len(caseDirs) == 0 {
		fatal("在 %s 下没找到用例（用例目录需含 go.mod 与 problem.txt）", *dir)
	}

	// 进程内锁、空案例库：评估要测的是「模型 + 工具 + 验证」这条链本身，
	// 不该让 Redis 或历史提示参与进来。
	fixer := runner.NewFixer(agent.New(cfg), coord.NewLocalLocker(), cases.Noop{}, cfg)

	fmt.Printf("模型: %s    用例: %d 个    重复: %d 次\n\n", cfg.Model, len(caseDirs), *repeat)

	var results []outcome
	row := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(row, "用例\t结果\t轮次\t耗时\t用例数\t改动\ttokens\t成本")
	for _, c := range caseDirs {
		for i := 0; i < *repeat; i++ {
			name := filepath.Base(c)
			if *repeat > 1 {
				name = fmt.Sprintf("%s#%d", name, i+1)
			}
			out := runOne(context.Background(), fixer, c, name, *maxIter, *timeout)
			results = append(results, out)
			_, _ = fmt.Fprintf(row, "%s\t%s\t%d\t%s\t%d\t%d 文件/%d 行\t%s\t%s\n",
				out.Name, verdictText(out), out.Steps, ms(float64(out.ElapsedMS)),
				out.TestsRun, out.ChangedFiles, out.ChangedLines,
				formatTokens(out.TotalTokens), formatCost(out.CostMicros))
			_ = row.Flush()
			// 失败原因单独打到 stderr：表格里塞不下，但排查时必须看得到。
			// 只打印摘要第一行，避免一次失败把整屏刷掉。
			if !out.OK && out.Output != "" {
				_, _ = fmt.Fprintf(os.Stderr, "  [%s] %s: %s\n", out.Name, out.Stage, firstLine(out.Output))
			}
		}
	}
	_ = row.Flush()

	sum := summarize(results)
	fmt.Println()
	fmt.Println("────────────────────────────────────────────")
	fmt.Printf("成功率 %d/%d（%.0f%%）\n", sum.Succeeded, sum.Cases, sum.SuccessRate*100)
	fmt.Printf("平均   %.1f 轮 / %s / %s tokens\n", sum.AvgSteps, ms(sum.AvgElapsedMS), formatTokens(int(sum.AvgTokens)))
	if sum.TotalCostMicros > 0 {
		fmt.Printf("总成本 %s 元（平均每次 %s 元）\n",
			formatCost(sum.TotalCostMicros), formatCost(sum.TotalCostMicros/int64(max(1, sum.Cases))))
	}
	// 这个数字必须单独说：它才是「通过」含金量的真相。
	if sum.PassedNoTests > 0 {
		fmt.Printf("注意：其中 %d 个用例的仓库没有测试，属于编译级通过\n", sum.PassedNoTests)
	}

	if *jsonOut != "" {
		if err := writeJSON(*jsonOut, sum, results); err != nil {
			fatal("写 JSON 失败: %v", err)
		}
		fmt.Printf("明细已写入 %s\n", *jsonOut)
	}

	// 有用例没通过就以非零退出：这样它能直接进 CI 当回归门禁。
	if sum.Succeeded < sum.Cases {
		os.Exit(1)
	}
}

// outcome 是一条用例的结果。
type outcome struct {
	Name             string `json:"name"`
	OK               bool   `json:"ok"`
	Stage            string `json:"stage"`
	Steps            int    `json:"steps"`
	ElapsedMS        int64  `json:"elapsed_ms"`
	TestsRun         int    `json:"tests_run"`
	ChangedFiles     int    `json:"changed_files"`
	ChangedLines     int    `json:"changed_lines"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	TotalTokens      int    `json:"total_tokens"`
	CostMicros       int64  `json:"cost_micros"`
	Output           string `json:"verify_output,omitempty"`
	Error            string `json:"error,omitempty"`
	Diff             string `json:"diff,omitempty"`
}

// summary 是一次评估的汇总，也是写进简历的那几个数字。
type summary struct {
	Cases           int     `json:"cases"`
	Succeeded       int     `json:"succeeded"`
	SuccessRate     float64 `json:"success_rate"`
	AvgSteps        float64 `json:"avg_steps"`
	AvgElapsedMS    float64 `json:"avg_elapsed_ms"`
	AvgTokens       float64 `json:"avg_tokens"`
	TotalCostMicros int64   `json:"total_cost_micros"`
	PassedNoTests   int     `json:"passed_no_tests"`
}

func runOne(ctx context.Context, fx *runner.Fixer, src, name string, maxIter int, timeout time.Duration) outcome {
	problem, err := os.ReadFile(filepath.Join(src, "problem.txt"))
	if err != nil {
		return outcome{Name: name, Error: "读取 problem.txt 失败: " + err.Error()}
	}

	tmp, err := os.MkdirTemp("", "fixpoint-eval-")
	if err != nil {
		return outcome{Name: name, Error: "创建临时目录失败: " + err.Error()}
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if err := copyTree(src, tmp); err != nil {
		return outcome{Name: name, Error: "复制用例失败: " + err.Error()}
	}
	if err := initRepo(ctx, tmp); err != nil {
		return outcome{Name: name, Error: err.Error()}
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	rep, err := fx.Fix(cctx, runner.Request{
		Repo:          tmp,
		Problem:       string(problem),
		MaxIterations: maxIter,
	})
	elapsed := time.Since(start)
	if err != nil {
		return outcome{Name: name, ElapsedMS: elapsed.Milliseconds(), Error: err.Error()}
	}

	return outcome{
		Name:             name,
		OK:               rep.OK,
		Stage:            rep.Verify.Stage,
		Steps:            rep.Steps,
		ElapsedMS:        elapsed.Milliseconds(),
		TestsRun:         rep.Verify.TestsRun,
		ChangedFiles:     rep.Change.Files,
		ChangedLines:     rep.Change.Lines(),
		PromptTokens:     rep.PromptTokens,
		CompletionTokens: rep.CompletionTokens,
		TotalTokens:      rep.TotalTokens,
		CostMicros:       rep.CostMicros,
		Output:           rep.Verify.Output,
		Diff:             rep.Diff,
	}
}

// findCases 列出含 go.mod + problem.txt 的子目录。
func findCases(root, only string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("读取用例目录 %s 失败: %w", root, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name())
		if only != "" && !strings.Contains(e.Name(), only) {
			continue
		}
		if _, err := os.Stat(filepath.Join(p, "go.mod")); err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(p, "problem.txt")); err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// copyTree 复制用例目录（跳过 .git，避免把上一次的仓库状态带进来）。
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		return copyFile(path, filepath.Join(dst, rel))
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// initRepo 把目录变成一个只有一次提交的 git 仓库。
//
// 必须显式带 user.name / user.email：CI 机器上通常没配全局 git 身份，
// 缺了这两个变量 commit 会直接失败，而报错信息跟「用例有问题」毫无关系。
func initRepo(ctx context.Context, dir string) error {
	steps := [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=fixpoint-eval", "-c", "user.email=eval@localhost", "commit", "-q", "-m", "fixture: 初始状态（含 bug）"},
	}
	for _, args := range steps {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s 失败: %w %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func summarize(results []outcome) summary {
	s := summary{Cases: len(results)}
	if len(results) == 0 {
		return s
	}
	var sumSteps, sumElapsed, sumTokens int64
	for _, r := range results {
		sumSteps += int64(r.Steps)
		sumElapsed += r.ElapsedMS
		sumTokens += int64(r.TotalTokens)
		s.TotalCostMicros += r.CostMicros
		if r.OK {
			s.Succeeded++
			if r.TestsRun == 0 {
				s.PassedNoTests++
			}
		}
	}
	n := float64(len(results))
	s.SuccessRate = float64(s.Succeeded) / n
	s.AvgSteps = float64(sumSteps) / n
	s.AvgElapsedMS = float64(sumElapsed) / n
	s.AvgTokens = float64(sumTokens) / n
	return s
}

func writeJSON(path string, sum summary, results []outcome) error {
	payload := struct {
		Summary summary   `json:"summary"`
		Results []outcome `json:"results"`
	}{Summary: sum, Results: results}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// firstLine 取摘要的第一行非空内容。
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func verdictText(o outcome) string {
	switch {
	case o.Error != "":
		return "出错"
	case o.OK:
		return "通过"
	case o.Stage != "":
		return "未过(" + o.Stage + ")"
	default:
		return "未过"
	}
}

func ms(v float64) string {
	return time.Duration(v * float64(time.Millisecond)).Round(100 * time.Millisecond).String()
}

func formatTokens(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func formatCost(micros int64) string {
	return fmt.Sprintf("%.4f", float64(micros)/1e6)
}

func fatal(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "错误："+format+"\n", args...)
	os.Exit(2)
}
