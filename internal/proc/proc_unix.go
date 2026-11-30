//go:build unix

package proc

import (
	"os/exec"
	"syscall"
)

// setup 让子进程成为独立进程组的组长，取消时对整组发 SIGKILL。
//
// 只杀直接子进程的话，go test 拉起的测试二进制会变成孤儿继续跑。
func setup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			// 进程组已经没了时退回杀直接子进程。
			return cmd.Process.Kill()
		}
		return nil
	}
}
