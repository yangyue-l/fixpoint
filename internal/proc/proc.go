// Package proc 统一处理外部命令的两个坑：
//
//  1. 超时/取消时只杀直接子进程不够——`go test` 会拉起测试二进制，
//     父进程被 kill 之后它们可能继续跑，占着 worktree 的文件句柄；
//  2. 命令输出可能非常大（一次失败的 go test 动辄几十上百 MB），
//     先全量读进内存再截断，等于拿进程内存换一个本来就不需要的信息。
package proc

import (
	"os/exec"
	"time"
)

// Setup 给 cmd 装上「取消时杀整棵进程树」的逻辑，并限制取消后等待 I/O 的时间。
//
// 必须在 cmd.Start / cmd.Run 之前调用。exec.CommandContext 默认的 Cancel
// 只杀直接子进程；这里按平台覆盖成杀进程组（Unix）或 taskkill /T（Windows）。
func Setup(cmd *exec.Cmd) {
	// 取消后如果子进程仍持有 stdout/stderr 管道，Wait 会一直等下去。
	// WaitDelay 给一个兜底窗口，超时后强制关闭管道。
	cmd.WaitDelay = 5 * time.Second
	setup(cmd)
}
