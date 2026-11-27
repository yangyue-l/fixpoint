// Package verify 是整条链路里唯一的真值来源。
//
// 设计取舍：agent 说「我修好了」一律不算数，只有 go build / vet / test 全绿才算数。
// 这不是不信任模型，而是自动改代码系统里唯一可靠的收敛信号——
// 没有硬验证，模型会用非常自信的语气交付一个编译不过的补丁。
package verify

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Result 是一次完整验证的结论。
type Result struct {
	OK      bool
	Stage   string // build / vet / test，失败发生在哪一步
	Output  string // 压缩后的失败摘要，直接回填给模型
	Elapsed time.Duration
}

type stage struct {
	name string
	args []string
}

// Run 依次执行 build → vet → test，遇到第一个失败即停止。
// 早停是有意的：build 都不过的情况下跑 test 只会产生更多噪音。
//
// build 的 -o 指向临时目录是必须的：go build ./... 遇到 main 包会把二进制
// 写到当前目录，这些产物会被 git 当成新增文件混进 diff，把补丁彻底弄脏。
func Run(ctx context.Context, dir string, timeout time.Duration) Result {
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	buildOut, err := os.MkdirTemp("", "codebug-build-")
	if err != nil {
		return Result{OK: false, Stage: "build", Output: "创建构建输出目录失败: " + err.Error(), Elapsed: time.Since(start)}
	}
	defer func() { _ = os.RemoveAll(buildOut) }()

	stages := []stage{
		{"build", []string{"build", "-o", buildOut, "./..."}},
		{"vet", []string{"vet", "./..."}},
		{"test", []string{"test", "./...", "-count=1"}},
	}

	for _, s := range stages {
		cmd := exec.CommandContext(cctx, "go", s.args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		body := string(out)

		if cctx.Err() == context.DeadlineExceeded {
			return Result{
				OK:      false,
				Stage:   s.name,
				Output:  "验证超时，已中断。可能存在死锁或测试阻塞。",
				Elapsed: time.Since(start),
			}
		}
		if err != nil {
			return Result{
				OK:      false,
				Stage:   s.name,
				Output:  summarize(body),
				Elapsed: time.Since(start),
			}
		}
	}
	return Result{OK: true, Stage: "done", Output: "build / vet / test 全部通过", Elapsed: time.Since(start)}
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
