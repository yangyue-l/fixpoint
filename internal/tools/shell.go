package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/liu/fixpoint/internal/proc"
)

type runCmdArgs struct {
	Cmd     string `json:"cmd"`
	Timeout int    `json:"timeout_sec"`
}

// allowedPrefixes 是命令白名单：只允许「构建、检查、测试、看差异」四类动作。
//
// 设计取舍：不做「黑名单 + 人工确认」，直接白名单。
// agent 拥有 shell 就等于拥有整台机器，任何"事后拦截"都是不可靠的；
// 白名单让危险操作在类型层面就不存在，代价是 agent 不能自由安装依赖——
// 而这个代价值得付。
var allowedPrefixes = []string{
	"go build", "go test", "go vet", "go fmt", "go mod tidy", "go mod download",
	"go list", "gofmt",
	"git diff", "git status", "git log", "git show",
	"rg ",
}

// shellMetaChars 是需要显式拒绝的 shell 元字符。
//
// 真实踩到的坑：模型很喜欢写 "go build ./... && go test ./..."。
// 我们的执行方式不经过 shell，&& 会被当成 go 的参数导致莫名其妙的报错，
// 更糟的是它给模型一种「能串联命令」的错觉。与其让它在错误里摸索，
// 不如在入口就明确拒绝并告诉它该怎么做。
var shellMetaChars = []string{"&&", "||", ";", "|", "&", ">", "<", "`", "$("}

func findShellMeta(s string) string {
	for _, m := range shellMetaChars {
		if strings.Contains(s, m) {
			return m
		}
	}
	return ""
}

// newRunCmd 执行白名单内的命令，工作目录锁定在隔离区。
func newRunCmd(g guard) *baseTool {
	return &baseTool{
		name: "run_cmd",
		desc: "在工作目录内执行验证命令。仅允许 go build / go test / go vet / go fmt / git diff|status|log|show 等只读或验证类命令。每次只执行一条命令，不支持 && 或管道串联。",
		params: map[string]*schema.ParameterInfo{
			"cmd":         p(schema.String, "要执行的完整命令，例如 \"go build ./...\" 或 \"go test ./internal/foo -run TestBar -v\"", true),
			"timeout_sec": p(schema.Integer, "超时秒数，默认 120，最大 600", false),
		},
		run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a runCmdArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			cmdline := strings.TrimSpace(a.Cmd)
			if cmdline == "" {
				return "", fmt.Errorf("cmd 不能为空")
			}
			if meta := findShellMeta(cmdline); meta != "" {
				return "", fmt.Errorf("命令包含 shell 元字符 %q，本工具不经过 shell，无法串联命令。请拆成多次调用，例如先 \"go build ./...\" 再 \"go test ./...\"", meta)
			}
			if !allowed(cmdline) {
				return "", fmt.Errorf("命令被拒绝：%q 不在白名单内。允许的前缀有 %s",
					cmdline, strings.Join(allowedPrefixes, " / "))
			}

			timeout := a.Timeout
			if timeout <= 0 {
				timeout = 120
			}
			if timeout > 600 {
				timeout = 600
			}
			cctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
			defer cancel()

			fields := strings.Fields(cmdline)
			cmd := exec.CommandContext(cctx, fields[0], fields[1:]...)
			cmd.Dir = g.root
			proc.Setup(cmd)

			// go test 失败时输出可能上百 MB；先截到 256KB 再交给 truncate，
			// 避免为了返回 8000 字节而把整段输出留在内存里。
			out := proc.NewCappedBuffer(256<<10, 64<<10)
			cmd.Stdout = out
			cmd.Stderr = out
			err := cmd.Run()
			body := truncate(out.String(), 8000)

			if cctx.Err() == context.DeadlineExceeded {
				return fmt.Sprintf("命令超时（%ds）已中断：%s\n%s", timeout, cmdline, body), nil
			}
			if err != nil {
				return fmt.Sprintf("命令失败：%s\n退出信息：%v\n输出：\n%s", cmdline, err, body), nil
			}
			if strings.TrimSpace(body) == "" {
				return fmt.Sprintf("命令成功（无输出）：%s", cmdline), nil
			}
			return fmt.Sprintf("命令成功：%s\n%s", cmdline, body), nil
		},
	}
}

func allowed(cmdline string) bool {
	c := strings.TrimSpace(cmdline)
	for _, pfx := range allowedPrefixes {
		p := strings.TrimSpace(pfx)
		if c == p || strings.HasPrefix(c, p+" ") {
			return true
		}
	}
	return false
}
