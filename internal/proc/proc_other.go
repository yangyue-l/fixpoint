//go:build !windows && !unix

package proc

import "os/exec"

// setup 在不支持进程组的平台上退回只杀直接子进程。
// 这些平台不是项目的部署目标，但保留实现让包能编译。
func setup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}
