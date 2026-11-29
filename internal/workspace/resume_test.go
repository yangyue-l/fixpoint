package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestResumeReusesWorktree 覆盖续跑的主路径：失败保留的工作区能被找回来，
// 而且里面「改了一半」的内容还在——这正是续跑相对重跑的全部价值。
func TestResumeReusesWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := OpenID(ctx, repo, "chain-1")
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	// 故意不 Close：模拟验证失败、工作区被保留
	if err := os.WriteFile(filepath.Join(ws.Dir(), "a.txt"), []byte("half\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	head := ws.Head()

	got, err := Resume(ctx, repo, ws.Dir())
	if err != nil {
		t.Fatalf("复用工作区失败: %v", err)
	}
	defer func() { _ = got.Close(ctx) }()

	if got.Dir() != ws.Dir() {
		t.Fatalf("应复用同一目录，期望 %s 实际 %s", ws.Dir(), got.Dir())
	}
	if got.Head() != head {
		t.Fatalf("基线应保持不变，期望 %s 实际 %s", head, got.Head())
	}
	body, err := os.ReadFile(filepath.Join(got.Dir(), "a.txt"))
	if err != nil {
		t.Fatalf("读文件失败: %v", err)
	}
	if normalizeEOL(string(body)) != "half\n" {
		t.Fatalf("上一次改了一半的内容应该还在，实际 %q", body)
	}
}

// TestResumeRefreshesAge 确认复用会刷新目录时间戳。
//
// 清理器只按目录年龄判断「有没有人要」。现场是失败时留下的，可能已经放了几十分钟，
// 不刷新的话，它会在另一个实例的下一轮清理里被整个删掉——而那时任务可能
// 正在里面改代码，删掉之后 agent 的每一步都会失败，报错还完全对不上原因。
func TestResumeRefreshesAge(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := OpenID(ctx, repo, "chain-age")
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	defer func() { _ = ws.Close(ctx) }()

	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(ws.Dir(), old, old); err != nil {
		t.Fatalf("调整目录时间失败: %v", err)
	}

	if _, err := Resume(ctx, repo, ws.Dir()); err != nil {
		t.Fatalf("复用工作区失败: %v", err)
	}

	st, err := os.Stat(ws.Dir())
	if err != nil {
		t.Fatalf("读目录信息失败: %v", err)
	}
	if age := time.Since(st.ModTime()); age > time.Minute {
		t.Fatalf("复用后目录时间戳应被刷新，实际还是 %s 前的", age.Round(time.Second))
	}
}

// TestResumeRejectsOtherRepo 确认不能把另一个仓库的工作区当成自己的。
//
// 没有这道校验，调用方传一个别的路径就等于让 agent 在任意目录里改代码。
func TestResumeRejectsOtherRepo(t *testing.T) {
	ctx := context.Background()
	repoA := initRepo(t)
	repoB := initRepo(t)

	ws, err := OpenID(ctx, repoA, "chain-x")
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	defer func() { _ = ws.Close(ctx) }()

	if _, err := Resume(ctx, repoB, ws.Dir()); err == nil {
		t.Fatal("拿 A 的工作区去跑 B 必须被拒绝")
	}
}

// TestResumeRejectsMissingDir 确认工作区被 sweep 清掉后能干净地报错，
// 由上层决定回落到「重新开一个」而不是把错误抛给用户。
func TestResumeRejectsMissingDir(t *testing.T) {
	repo := initRepo(t)
	if _, err := Resume(context.Background(), repo, WorktreePath("not-exist")); err == nil {
		t.Fatal("目录不存在时应报错")
	}
}

// TestOpenIDUsesFixedName 确认续跑能靠 id 找回目录：这是整套机制的地基。
func TestOpenIDUsesFixedName(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)

	ws, err := OpenID(ctx, repo, "fixed-1")
	if err != nil {
		t.Fatalf("创建工作区失败: %v", err)
	}
	defer func() { _ = ws.Close(ctx) }()

	if want := WorktreePath("fixed-1"); ws.Dir() != want {
		t.Fatalf("工作区路径应由 id 决定，期望 %s 实际 %s", want, ws.Dir())
	}
}
