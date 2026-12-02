package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/store"
)

// gitIn 在 dir 里跑一条 git 命令，失败即结束用例。
func gitIn(t *testing.T, dir string, args ...string) string {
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

// patchFixture 造一个只含一次提交的仓库，以及一份「给 a.txt 加一行」的补丁。
func patchFixture(t *testing.T) (repo, head, patch string) {
	t.Helper()
	repo = t.TempDir()
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	head = strings.TrimSpace(gitIn(t, repo, "rev-parse", "HEAD"))

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	patch = gitIn(t, repo, "diff")
	gitIn(t, repo, "checkout", "--", ".")
	return repo, head, patch
}

// newPatchServer 造一个能抢仓库锁的服务（TTL / 等待时间必须显式给，
// 否则锁的行为取决于零值，用例会变得不可解释）。
func newPatchServer(t *testing.T) *Server {
	t.Helper()
	return newAuthServer(t, "", config.Config{
		RepoLockTTL:  10 * time.Second,
		RepoLockWait: time.Second,
	})
}

// saveTask 直接往存储里塞一条任务，省掉「真跑一次 agent」的成本。
func saveTask(t *testing.T, srv *Server, task *store.Task) {
	t.Helper()
	if err := srv.store.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("写任务失败: %v", err)
	}
}

// TestDownloadPatch 覆盖补丁下载的三种结局：成功、未结束、没有补丁。
func TestDownloadPatch(t *testing.T) {
	srv := newPatchServer(t)
	repo, head, patch := patchFixture(t)

	saveTask(t, srv, &store.Task{
		ID: "t-ok", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusSucceeded, Diff: patch, BaseCommit: head,
	})
	saveTask(t, srv, &store.Task{
		ID: "t-running", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusRunning,
	})
	saveTask(t, srv, &store.Task{
		ID: "t-nodiff", RepoPath: repo, Problem: "p", Kind: store.TaskKindVerify,
		Status: store.StatusSucceeded,
	})

	if w := do(srv, "GET", "/api/v1/tasks/t-nope/patch", "", nil); w.Code != 404 {
		t.Fatalf("任务不存在应 404，实际 %d", w.Code)
	}

	w := do(srv, "GET", "/api/v1/tasks/t-ok/patch", "", nil)
	if w.Code != 200 {
		t.Fatalf("应 200，实际 %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/x-patch") {
		t.Fatalf("Content-Type 应为 text/x-patch，实际 %q", ct)
	}
	if !strings.Contains(w.Header().Get("Content-Disposition"), "t-ok.patch") {
		t.Fatalf("应带下载文件名，实际 %q", w.Header().Get("Content-Disposition"))
	}
	if !strings.Contains(w.Body.String(), "diff --git") {
		t.Fatal("响应体应是补丁正文")
	}

	if w := do(srv, "GET", "/api/v1/tasks/t-running/patch", "", nil); w.Code != 409 {
		t.Fatalf("任务未结束应 409，实际 %d", w.Code)
	}
	if w := do(srv, "GET", "/api/v1/tasks/t-nodiff/patch", "", nil); w.Code != 404 {
		t.Fatalf("没有补丁应 404，实际 %d", w.Code)
	}
}

// TestApplyPatch 覆盖补丁回收的主路径：打上去、内容生效。
func TestApplyPatch(t *testing.T) {
	srv := newPatchServer(t)
	repo, head, patch := patchFixture(t)

	saveTask(t, srv, &store.Task{
		ID: "t-apply", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusSucceeded, Diff: patch, BaseCommit: head,
	})

	w := do(srv, "POST", "/api/v1/tasks/t-apply/apply", "", nil)
	if w.Code != 200 {
		t.Fatalf("应 200，实际 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"applied":true`) {
		t.Fatalf("响应应说明已应用: %s", w.Body.String())
	}

	got, err := os.ReadFile(filepath.Join(repo, "a.txt"))
	if err != nil {
		t.Fatalf("读文件失败: %v", err)
	}
	if !strings.Contains(strings.ReplaceAll(string(got), "\r\n", "\n"), "world") {
		t.Fatalf("补丁没有真正落到工作区，内容为 %q", got)
	}
}

// TestApplyPatchGuards 覆盖四道闸门里能独立验证的三道。
func TestApplyPatchGuards(t *testing.T) {
	srv := newPatchServer(t)
	repo, head, patch := patchFixture(t)

	// 1) 非 succeeded：失败任务的 diff 是没通过验证的半成品
	saveTask(t, srv, &store.Task{
		ID: "t-failed", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusFailed, Diff: patch, BaseCommit: head,
	})
	if w := do(srv, "POST", "/api/v1/tasks/t-failed/apply", "", nil); w.Code != 409 {
		t.Fatalf("失败任务应 409，实际 %d", w.Code)
	}

	// 2) 没有基线：无法确认补丁是否错位，必须拒绝而不是放行
	saveTask(t, srv, &store.Task{
		ID: "t-nobase", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusSucceeded, Diff: patch,
	})
	if w := do(srv, "POST", "/api/v1/tasks/t-nobase/apply", "", nil); w.Code != 409 {
		t.Fatalf("缺基线应 409，实际 %d", w.Code)
	}

	// 3) 基线漂移：仓库多了一次提交，补丁不再基于当前 HEAD
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "moved")

	saveTask(t, srv, &store.Task{
		ID: "t-stale", RepoPath: repo, Problem: "p", Kind: store.TaskKindFix,
		Status: store.StatusSucceeded, Diff: patch, BaseCommit: head,
	})
	w := do(srv, "POST", "/api/v1/tasks/t-stale/apply", "", nil)
	if w.Code != 409 {
		t.Fatalf("基线漂移应 409，实际 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"expected"`) || !strings.Contains(w.Body.String(), `"actual"`) {
		t.Fatalf("应把两边基线都返回，便于排错: %s", w.Body.String())
	}
}
