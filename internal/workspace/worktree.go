// Package workspace 提供 agent 的唯一作业区域。
//
// 设计取舍：不做「备份 + 原地修改」，而是在用户仓库 HEAD 上开一个 detached
// git worktree。这样 agent 无论怎么改都碰不到主工作区，退出时删掉目录即可，
// 也不需要自己实现 diff 与回滚——git 本身就是最好的快照工具。
package workspace

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Workspace 是一个隔离的临时 git 工作区。
type Workspace struct {
	repoRoot string // 用户原始仓库，仅用于 git worktree 管理
	dir      string // agent 的实际作业目录
}

// Abs 校验目录存在并返回绝对路径。
func Abs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("解析路径失败: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("目录不存在: %s", p)
	}
	return abs, nil
}

// Open 在 repoRoot 的 HEAD 上创建隔离工作区。
func Open(ctx context.Context, repoRoot string) (*Workspace, error) {
	abs, err := Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	if _, err := git(ctx, abs, "rev-parse", "--git-dir"); err != nil {
		return nil, fmt.Errorf("%s 不是 git 仓库（隔离与 diff 都依赖 git）: %w", abs, err)
	}

	tmp, err := os.MkdirTemp("", "codebug-wt-")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}
	// git worktree add 要求目标路径不存在或为空，这里先移除占位目录交给 git 创建
	if err := os.RemoveAll(tmp); err != nil {
		return nil, err
	}
	if _, err := git(ctx, abs, "worktree", "add", "--detach", tmp, "HEAD"); err != nil {
		return nil, fmt.Errorf("创建 worktree 失败: %w", err)
	}
	return &Workspace{repoRoot: abs, dir: tmp}, nil
}

// Dir 返回 agent 的作业目录。
func (w *Workspace) Dir() string { return w.dir }

// RepoRoot 返回用户原始仓库路径。
func (w *Workspace) RepoRoot() string { return w.repoRoot }

// Diff 返回相对 HEAD 的完整改动，包含 agent 新建的文件。
//
// 两个细节：
//  1. 先 add -A 是为了让 untracked 文件也进 diff，只影响临时 worktree 的 index。
//  2. 二进制产物（.exe / .test / 编译缓存）单独排除——把它们塞进 patch
//     会让 diff 变成一堆 "Binary files differ"，人根本没法 review。
func (w *Workspace) Diff(ctx context.Context) (string, error) {
	if _, err := git(ctx, w.dir, "add", "-A"); err != nil {
		return "", err
	}

	numstat, err := git(ctx, w.dir, "diff", "--cached", "--numstat", "HEAD")
	if err != nil {
		return "", err
	}
	var binaries []string
	for _, line := range strings.Split(numstat, "\n") {
		f := strings.SplitN(line, "\t", 3)
		// 二进制文件在 numstat 里增删行数都显示为 "-"
		if len(f) == 3 && f[0] == "-" && f[1] == "-" {
			binaries = append(binaries, f[2])
		}
	}

	args := []string{"diff", "--cached", "--no-color", "HEAD"}
	for _, b := range binaries {
		args = append(args, ":(exclude)"+b)
	}
	out, err := git(ctx, w.dir, args...)
	if err != nil {
		return out, err
	}
	if len(binaries) > 0 {
		out += "\n（以下二进制产物未纳入 diff：" + strings.Join(binaries, ", ") + "）\n"
	}
	return out, nil
}

// Close 清理 worktree。即使 git 命令失败也要确保目录被删掉，不留垃圾。
func (w *Workspace) Close(ctx context.Context) error {
	if w == nil || w.dir == "" {
		return nil
	}
	if _, err := git(ctx, w.repoRoot, "worktree", "remove", "--force", w.dir); err != nil {
		_ = os.RemoveAll(w.dir)
		_, _ = git(ctx, w.repoRoot, "worktree", "prune")
	}
	w.dir = ""
	return nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("git %s: %w %s",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
