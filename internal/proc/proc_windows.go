//go:build windows

package proc

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

// setup 在 Windows 上用 taskkill /T 杀掉整棵进程树。
//
// Process.Kill 只结束直接子进程；go test 拉起的测试二进制是它的子进程，
// 不一起杀会继续占着工作区文件，下一次续跑/清理就可能撞上文件锁。
func setup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// /T 连带子进程，/F 强制结束。给 taskkill 自己一个上限，
		// 避免它在异常环境里挂住，把取消路径也拖死。
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
			// taskkill 不可用时退回只杀直接子进程。
			_ = cmd.Process.Kill()
		}
		// 返回 nil：让 Wait 报告 context 的取消原因，而不是 taskkill 的退出码。
		return nil
	}
}
