package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// initRepo 造一个带一次提交的最小仓库。
func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		// 测试机上不一定配了全局 user.name / user.email
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s 失败: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init", "-q")
	run("checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")
	return dir
}

// TestSweepRemovesAbandonedWorktree 覆盖 worker 被 kill 后的真实场景：
// worktree 目录还在、主仓库的注册项也还在，而干活的那个进程已经没了。
//
// 清理之后 git 不能再报「工作树已存在」，否则下一次修复建 worktree 会失败。
func TestSweepRemovesAbandonedWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := Open(ctx, repo)
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	dir := ws.Dir()
	// 刻意不调用 Close：模拟进程被 kill，defer 根本没跑

	// 把目录时间往前拨，让它看起来像「很久以前的遗留物」
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatalf("调整目录时间失败: %v", err)
	}

	n, err := Sweep(ctx, filepath.Dir(dir), time.Hour)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if n < 1 {
		t.Fatalf("应该清理掉至少 1 个遗留目录，实际 %d", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("遗留目录没被删掉: %v", err)
	}

	// 注册项也必须没了，否则下一次 `git worktree add` 会撞名
	out, err := git(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatalf("列 worktree 失败: %v", err)
	}
	if strings.Count(out, "worktree ") != 1 {
		t.Fatalf("仓库里应只剩主工作区，实际:\n%s", out)
	}
}

// TestSweepKeepsFreshWorktree 确认还在跑的任务不会被误杀。
// 年龄门槛写错的表现是「跑到一半的 worktree 被清掉」，而那种 bug 极难复现。
func TestSweepKeepsFreshWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := Open(ctx, repo)
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	defer func() { _ = ws.Close(ctx) }()

	if _, err := Sweep(ctx, filepath.Dir(ws.Dir()), time.Hour); err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if _, err := os.Stat(ws.Dir()); err != nil {
		t.Fatalf("刚建的 worktree 不该被清理: %v", err)
	}
}

// TestRepoOf 覆盖从 .git 文件反查仓库路径的解析。
func TestRepoOf(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := Open(ctx, repo)
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	defer func() { _ = ws.Close(ctx) }()

	got := repoOf(ws.Dir())
	if !strings.EqualFold(filepath.Clean(got), filepath.Clean(repo)) {
		t.Fatalf("反查仓库路径不对:\n got=%s\nwant=%s", got, repo)
	}

	// 没有 .git 文件的目录（建到一半就崩了）应返回空，而不是乱猜
	if got := repoOf(t.TempDir()); got != "" {
		t.Fatalf("没有 .git 文件时应返回空，实际 %q", got)
	}
}
