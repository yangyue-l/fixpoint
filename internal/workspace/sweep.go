package workspace

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Sweep 清理被遗弃的 worktree 目录与注册项。
//
// 为什么需要：worker 被 kill（OOM、超时强杀、容器被杀）时，Workspace.Close
// 根本没机会执行。留下的不只是一个临时目录——主仓库的 .git/worktrees/ 里
// 还挂着一条注册项，之后 git 会一直抱怨「工作树已存在」，而那条注册项指向的
// 目录可能已经被清掉了。
//
// 判据用「目录年龄」而不是「有没有进程在用」：Windows 上要判断谁持有目录
// 得遍历句柄表，代价远超收益。而一次修复的硬上限是 30 分钟，超过 minAge
// 还没被删掉的 worktree 一定是没人管了。
func Sweep(ctx context.Context, root string, minAge time.Duration) (int, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}

	// 需要 prune 的仓库集合：删掉目录之后，注册项还留在各自的 .git 里
	repos := make(map[string]struct{})
	removed := 0

	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "fixpoint-wt-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil {
			continue // 刚被别的进程删掉，正常
		}
		if time.Since(info.ModTime()) < minAge {
			continue // 可能是正在跑的任务
		}

		// 先记下仓库，再删目录：删完就再也读不到 .git 文件了
		if repo := repoOf(dir); repo != "" {
			repos[repo] = struct{}{}
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("清理遗留 worktree %s 失败（跳过）: %v", dir, err)
			continue
		}
		removed++
	}

	for repo := range repos {
		// prune 会摘掉「目录已不存在」的注册项。放最后统一做：
		// 同一个仓库可能有多个遗留 worktree，一次 prune 就够。
		if _, err := git(ctx, repo, "worktree", "prune"); err != nil {
			log.Printf("清理仓库 %s 的 worktree 注册项失败（跳过）: %v", repo, err)
		}
	}
	return removed, nil
}

// repoOf 从 worktree 的 .git 文件里反查它属于哪个仓库。
//
// worktree 里的 .git 是个文件而不是目录，内容形如：
//
//	gitdir: D:/code/foo/.git/worktrees/fixpoint-wt-123456
//
// 往上两级去掉 worktrees/<name> 就是 .git 目录，再上一级就是仓库根。
func repoOf(worktreeDir string) string {
	body, err := os.ReadFile(filepath.Join(worktreeDir, ".git"))
	if err != nil {
		return "" // 建到一半就崩了，没有 .git 文件，直接删掉即可
	}
	const prefix = "gitdir:"
	line := strings.TrimSpace(string(body))
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(line, prefix))

	worktreesDir := filepath.Dir(gitdir) // <repo>/.git/worktrees
	if !strings.EqualFold(filepath.Base(worktreesDir), "worktrees") {
		return "" // 不是标准布局（比如 submodule），不碰
	}
	return filepath.Dir(filepath.Dir(worktreesDir)) // <repo>
}
