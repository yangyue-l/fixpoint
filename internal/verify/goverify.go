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
	"os/exec"
	"strings"
	"sync"
	"time"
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
}

// Run 依次执行 build → vet → test，遇到第一个失败即停止。
// 早停是有意的：build 都不过的情况下跑 test 只会产生更多噪音。
//
// 这里刻意不给 build 加 -o：早先为了让 main 包的二进制不落在工作区，
// 用了 `go build -o <临时目录> ./...`，结果纯库模块会直接报
// "no main packages to build"——把一个完全正常的仓库判成编译失败。
// 现在交给 diff 的二进制过滤去兜（补丁里本来就不收二进制），
// 临时 worktree 里多一个可执行文件没有任何害处。
func Run(ctx context.Context, dir string, timeout time.Duration) Result {
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stages := []stage{
		{"build", []string{"build", "./..."}},
		{"vet", []string{"vet", "./..."}},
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
	out, err := cmd.CombinedOutput()
	body := string(out)

	if ctx.Err() == context.DeadlineExceeded {
		return Result{
			OK:      false,
			Stage:   s.name,
			Output:  "验证超时，已中断。可能存在死锁或测试阻塞。",
			Elapsed: time.Since(start),
		}, true
	}
	if err != nil {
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

	tally := &testTally{}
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
	body    bytes.Buffer
	tests   int
	fails   int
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
		t.body.Write(line)
		t.body.WriteByte('\n')
		return
	}
	if ev.Output != "" {
		t.body.WriteString(ev.Output)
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
		body = body[:6000] + "\n...（验证输出已截断）"
	}
	return body
}
