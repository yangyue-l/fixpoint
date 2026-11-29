package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRun 在 dir 里跑一条 git 命令并返回输出，失败直接结束用例。
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s 失败: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// stagedPatch 造一份「修改 a.txt」的补丁，并把仓库还原到基线。
//
// 这样测试拿到的 patch 是从真实 git 里产出的，而不是手写的字符串——
// 手工拼 patch 很容易拼出“看着像但 git 不认”的东西，测了等于没测。
func stagedPatch(t *testing.T, repo string) string {
	t.Helper()
	path := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(path, []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	patch := gitRun(t, repo, "diff")
	gitRun(t, repo, "checkout", "--", ".")
	return patch
}

// normalizeEOL 把 CRLF 归一成 LF，用于跨平台比较文件内容。
func normalizeEOL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// TestHeadAndApplyPatch 覆盖补丁交付的主路径：取基线 → 应用 → 内容生效。
func TestHeadAndApplyPatch(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	head, err := Head(ctx, repo)
	if err != nil {
		t.Fatalf("读取 HEAD 失败: %v", err)
	}
	if len(head) != 40 {
		t.Fatalf("HEAD 应是 40 位 SHA，实际 %q", head)
	}

	patch := stagedPatch(t, repo)
	if !strings.Contains(patch, "diff --git") {
		t.Fatalf("没拿到有效补丁: %q", patch)
	}

	res, err := ApplyPatch(ctx, repo, patch)
	if err != nil {
		t.Fatalf("应用补丁失败: %v", err)
	}
	if res.Files != 1 {
		t.Fatalf("应报告 1 个改动文件，实际 %d", res.Files)
	}

	got, err := os.ReadFile(filepath.Join(repo, "a.txt"))
	if err != nil {
		t.Fatalf("读文件失败: %v", err)
	}
	// 按工作区风格比对：Windows 上 core.autocrlf 会把补丁写成 CRLF，
	// 那正是 --ignore-whitespace 想达到的效果，不该算失败。
	if normalizeEOL(string(got)) != "hello\nworld\n" {
		t.Fatalf("补丁没有真正生效，文件内容为 %q", got)
	}

	// apply 不该动 HEAD：落不落 commit 是调用方的决定
	after, err := Head(ctx, repo)
	if err != nil || after != head {
		t.Fatalf("apply 不应改变 HEAD，期望 %s 实际 %s（err=%v）", head, after, err)
	}
}

// TestApplyPatchStripsBinaryNote 确认 Diff 末尾那段人类可读的说明不会破坏 patch。
//
// 这段说明是给 review 的人看的，但 git apply 会把它当成残缺的 hunk，
// 直接报 "patch fragment without header"——必须裁掉才能用。
func TestApplyPatchStripsBinaryNote(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)
	patch := stagedPatch(t, repo)

	withNote := patch + diffBinaryNotePrefix + "build/app.exe）\n"
	if _, err := ApplyPatch(ctx, repo, withNote); err != nil {
		t.Fatalf("带说明的补丁应能正常应用，实际失败: %v", err)
	}
}

// TestApplyPatchRefusesWhenRepoChanged 覆盖最危险的一种情况：
// 仓库已经变了，补丁还按老基线打——git 也许能“聪明地”打上去，
// 但那是一次静默损坏。所以调用方必须先比对 HEAD，这里只保证
// 补丁内容对不上时仓库一个字节都不会被改。
func TestApplyPatchRefusesWhenRepoChanged(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)
	patch := stagedPatch(t, repo)

	// 把基线往下推一格，补丁的上下文就不再匹配
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\nthere\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}

	if _, err := ApplyPatch(ctx, repo, patch); err == nil {
		t.Fatal("内容已变更时应用补丁必须失败，否则就是静默损坏")
	}

	got, err := os.ReadFile(filepath.Join(repo, "a.txt"))
	if err != nil {
		t.Fatalf("读文件失败: %v", err)
	}
	if string(got) != "hello\nthere\n" {
		t.Fatalf("失败的 apply 不该改动仓库，实际内容 %q", got)
	}
}

// TestApplyPatchRejectsGarbage 确认非 diff 输入被挡在 git 之外。
func TestApplyPatchRejectsGarbage(t *testing.T) {
	repo := initRepo(t)
	if _, err := ApplyPatch(context.Background(), repo, "这不是补丁\n"); err == nil {
		t.Fatal("非 diff 内容必须被拒绝")
	}
}
