// Package verify 是整条链路里唯一的真值来源。
//
// 设计取舍：agent 说「我修好了」一律不算数，只有 go build / vet / test 全绿才算数。
// 这不是不信任模型，而是自动改代码系统里唯一可靠的收敛信号——
// 没有硬验证，模型会用非常自信的语气交付一个编译不过的补丁。
package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/liu/fixpoint/internal/proc"
	"github.com/liu/fixpoint/internal/textutil"
)

// Result 是一次完整验证的结论。
type Result struct {
	OK      bool
	Stage   string // build / vet / test，失败发生在哪一步
	Output  string // 压缩后的失败摘要，直接回填给模型
	Elapsed time.Duration

	// TestsRun 是实际跑过的用例数（含子测试）。它回答的是「这次验证有多硬」：
	// 0 表示仓库里根本没有测试，那么即便 OK 为真，也只是编译级通过——
	// 很多 bug 在编译层面完全看不出来，这种「通过」不该和真的跑过断言混为一谈。
	TestsRun int
	// TestsFailed 是失败用例数，失败摘要之外再给一个可统计的数字。
	TestsFailed int
}

type stage struct {
	name string
	args []string
	// ignore 是「这段输出不算失败」的模式串。
	//
	// 目前只用于纯库模块：`go build -o <目录> ./...` 在没有 main 包时会报
	// "no main packages to build"，但这不是编译失败——所有包都已经被
	// 完整地类型检查过了，只是没有二进制可产出。把它判成失败，等于
	// 让绝大多数纯库项目（包括本项目的评估用例）一律验证不通过。
	ignore string
}

// noMainPackages 是纯库模块在 build 阶段的固定报错。
const noMainPackages = "no main packages to build"

// Run 依次执行 build → vet → test，遇到第一个失败即停止。
// 早停是有意的：build 都不过的情况下跑 test 只会产生更多噪音。
//
// build 的产物落到临时目录，不落在被测仓库里。这一点对两个调用方都重要：
//   - /verify 直接跑在用户的原仓库上，`go build ./...` 会在仓库根留下
//     一堆 .exe，等于验证一次污染一次；
//   - 修复流程跑在 worktree 上，产物会混进 diff 与改动规模统计。
func Run(ctx context.Context, dir string, timeout time.Duration) Result {
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	outDir, err := os.MkdirTemp("", "fixpoint-build-")
	if err != nil {
		return Result{
			Stage:   "build",
			Output:  "创建编译输出目录失败: " + err.Error(),
			Elapsed: time.Since(start),
		}
	}
	defer func() { _ = os.RemoveAll(outDir) }()

	stages := []stage{
		{name: "build", args: []string{"build", "-o", outDir, "./..."}, ignore: noMainPackages},
		{name: "vet", args: []string{"vet", "./..."}},
	}
	for _, s := range stages {
		if res, done := runStage(cctx, dir, s, start); done {
			return res
		}
	}

	return runTests(cctx, dir, start)
}

// runStage 跑 build / vet，失败时返回结果；done 为 false 表示这一步通过。
func runStage(ctx context.Context, dir string, s stage, start time.Time) (Result, bool) {
	cmd := exec.CommandContext(ctx, "go", s.args...)
	cmd.Dir = dir
	proc.Setup(cmd)

	// 输出可能非常大（几千个编译错误），只保留头尾各 256KB，
	// 既不丢关键信息，也不会让一个失败的命令把进程内存撑爆。
	out := proc.NewCappedBuffer(256<<10, 256<<10)
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	body := out.String()

	if ctx.Err() == context.DeadlineExceeded {
		return Result{
			OK:      false,
			Stage:   s.name,
			Output:  "验证超时，已中断。可能存在死锁或测试阻塞。",
			Elapsed: time.Since(start),
		}, true
	}
	if err != nil {
		// 纯库模块没有二进制可产出，但包已经编译过了，不算失败
		if s.ignore != "" && strings.Contains(body, s.ignore) {
			return Result{}, false
		}
		return Result{
			OK:      false,
			Stage:   s.name,
			Output:  summarize(body),
			Elapsed: time.Since(start),
		}, true
	}
	return Result{}, false
}

// runTests 跑测试并统计用例数。
//
// 为什么用 -json 而不是直接看退出码：退出码只能回答「有没有挂」，
// 回答不了「到底跑了几个用例」。没有这个数字，一个零测试的仓库
// 和一个跑了两百条断言才通过的仓库，在结果里长得一模一样。
func runTests(ctx context.Context, dir string, start time.Time) Result {
	cmd := exec.CommandContext(ctx, "go", "test", "./...", "-count=1", "-json")
	cmd.Dir = dir
	proc.Setup(cmd)

	tally := newTestTally()
	cmd.Stdout = tally
	cmd.Stderr = tally

	err := cmd.Run()
	res := Result{
		Stage:       "test",
		Elapsed:     time.Since(start),
		TestsRun:    tally.run(),
		TestsFailed: tally.failed(),
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.Output = "验证超时，已中断。可能存在死锁或测试阻塞。"
		return res
	}
	if err != nil {
		res.Output = summarize(tally.text())
		if res.Output == "" {
			// -json 输出解析不出东西时别交空白：模型拿到空摘要只能瞎猜。
			res.Output = "go test 失败，但未能解析出错误详情"
		}
		return res
	}
	res.OK = true
	res.Stage = "done"
	res.Output = "build / vet / test 全部通过"
	return res
}

// testTally 逐行解析 go test -json 的输出，统计用例数并还原人类可读的日志。
//
// 那串 JSON 是流式的、可能被任意分块写入，所以要自己攒行；
// 加锁则是因为 exec 在 stdout/stderr 不是同一个接口值时会并行写。
type testTally struct {
	mu      sync.Mutex
	partial []byte
	body    *proc.CappedBuffer
	tests   int
	fails   int
}

func newTestTally() *testTally {
	// 人类可读的测试日志只用于失败摘要，头尾各留 256KB 足够定位问题；
	// 统计用例数不依赖这段文本，所以截断不影响 TestsRun / TestsFailed。
	return &testTally{body: proc.NewCappedBuffer(256<<10, 256<<10)}
}

func (t *testTally) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.partial = append(t.partial, p...)
	for {
		i := bytes.IndexByte(t.partial, '\n')
		if i < 0 {
			break
		}
		t.handle(t.partial[:i])
		t.partial = t.partial[i+1:]
	}
	return len(p), nil
}

// handle 处理一整行。不是 JSON 的行（go 本身报错、编译错误）按原文保留。
func (t *testTally) handle(line []byte) {
	line = bytes.TrimRight(line, "\r")
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var ev struct {
		Action string `json:"Action"`
		Test   string `json:"Test"`
		Output string `json:"Output"`
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		_, _ = t.body.Write(line)
		_, _ = t.body.WriteString("\n")
		return
	}
	if ev.Output != "" {
		_, _ = t.body.WriteString(ev.Output)
	}
	// 只数叶子用例：子测试通过会同时让父用例 pass，按 Test 非空统计会重复计一次。
	if ev.Test == "" || strings.Contains(ev.Test, "/") {
		return
	}
	switch ev.Action {
	case "pass":
		t.tests++
	case "fail":
		t.tests++
		t.fails++
	}
}

func (t *testTally) run() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tests
}

func (t *testTally) failed() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fails
}

func (t *testTally) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.partial) > 0 {
		return t.body.String() + string(t.partial)
	}
	return t.body.String()
}

// summarize 压缩 go 的失败输出。
//
// 这是必需的而非美化：go test 失败动辄几百行，原样回填会让上下文迅速爆掉，
// 模型反而抓不住关键信号。这里只保留「文件位置 + 失败用例 + 核心错误」。
func summarize(out string) string {
	lines := strings.Split(out, "\n")
	var key []string
	seen := make(map[string]struct{}, len(lines))

	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		hit := strings.HasPrefix(t, "# ") ||
			strings.Contains(t, ".go:") ||
			strings.HasPrefix(t, "--- FAIL") ||
			strings.HasPrefix(t, "FAIL") ||
			strings.Contains(t, "undefined") ||
			strings.Contains(t, "cannot use") ||
			strings.Contains(t, "declared and not used") ||
			strings.Contains(t, "panic:")
		if !hit {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		key = append(key, l)
		if len(key) >= 120 {
			break
		}
	}

	if len(key) == 0 {
		// 提取不到关键行时退回原文，但只给前 80 行
		if len(lines) > 80 {
			lines = lines[:80]
		}
		key = lines
	}
	body := strings.Join(key, "\n")
	if len(body) > 6000 {
		body = textutil.Cut(body, 6000) + "\n...（验证输出已截断）"
	}
	return body
}
