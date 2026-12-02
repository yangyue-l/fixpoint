package workspace

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// diffBinaryNotePrefix 是 Diff 追加在补丁末尾的「二进制被排除」说明。
//
// 它不是 patch 的一部分：git apply 会把这行当成一个残缺的 hunk 报错
// （patch fragment without header）。所以 apply 前必须裁掉。
// 两处共用同一个前缀，避免哪天文案改了一边、另一边还在按老字符串找。
const diffBinaryNotePrefix = "\n（以下二进制产物未纳入 diff："

// Head 返回仓库当前的 HEAD 提交。
func Head(ctx context.Context, repoRoot string) (string, error) {
	abs, err := Abs(repoRoot)
	if err != nil {
		return "", err
	}
	out, err := git(ctx, abs, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("读取仓库 HEAD 失败（空仓库没有提交可作基线）: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// ApplyResult 是一次补丁应用的结果。
type ApplyResult struct {
	// Files 是补丁涉及的文件数，取自 `git apply --numstat`。
	Files int `json:"files"`
}

// ApplyPatch 把一份 diff 应用到仓库工作区。
//
// 四个刻意的选择：
//  1. 先 --check 再真 apply。检查和应用之间虽然仍有理论上的竞态窗口，
//     但仓库锁把这个窗口挡住了——apply 必须在持锁状态下调用。
//  2. --ignore-whitespace 是为了 Windows 的 CRLF 仓库：补丁由 LF 的 worktree
//     产出，直接打到 CRLF 工作区会整片失配，而那不是补丁的错误。
//  3. 补丁走临时文件而不是 stdin：git 从 stdin 读 patch 时，报错里不会有
//     「第几个 hunk 失败」这种定位信息，而那正是人工排错时唯一有用的东西。
//  4. 只 apply 不 commit。落到哪个分支、要不要提交，是调用方的决定，
//     工具不该替用户做这个动作——这也是「只改工作区」这条边界的延伸。
func ApplyPatch(ctx context.Context, repoRoot, patch string) (ApplyResult, error) {
	abs, err := Abs(repoRoot)
	if err != nil {
		return ApplyResult{}, err
	}
	if _, err := git(ctx, abs, "rev-parse", "--git-dir"); err != nil {
		return ApplyResult{}, fmt.Errorf("%s 不是 git 仓库: %w", abs, err)
	}

	body := stripBinaryNote(patch)
	if strings.TrimSpace(body) == "" {
		return ApplyResult{}, fmt.Errorf("补丁为空")
	}

	f, err := os.CreateTemp("", "fixpoint-*.patch")
	if err != nil {
		return ApplyResult{}, fmt.Errorf("创建临时补丁文件失败: %w", err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	if _, err := f.WriteString(body); err != nil {
		return ApplyResult{}, fmt.Errorf("写入临时补丁失败: %w", err)
	}

	// 只统计不应用：失败提前在这里暴露，仓库一个字节都不会被改
	numstat, err := git(ctx, abs, "apply", "--numstat", f.Name())
	if err != nil {
		return ApplyResult{}, fmt.Errorf("补丁无法解析（可能已损坏或不是 diff）: %w", err)
	}
	if _, err := git(ctx, abs, "apply", "--check", "--ignore-whitespace", f.Name()); err != nil {
		return ApplyResult{}, fmt.Errorf("补丁无法应用（仓库内容与基线不一致，或存在冲突）: %w", err)
	}
	if _, err := git(ctx, abs, "apply", "--ignore-whitespace", f.Name()); err != nil {
		return ApplyResult{}, fmt.Errorf("应用补丁失败: %w", err)
	}

	return ApplyResult{Files: countNumstat(numstat)}, nil
}

// stripBinaryNote 裁掉 Diff 末尾那段人类可读的说明，只留纯 patch。
func stripBinaryNote(patch string) string {
	if i := strings.Index(patch, diffBinaryNotePrefix); i >= 0 {
		return patch[:i]
	}
	return patch
}

// countNumstat 数 --numstat 输出里的文件数。
//
// 二进制文件那两列是 "-"，同样算一个改动文件——apply 之后它确实被动到了，
// 只是没法用行数衡量。这一点和 Diff 统计里「二进制不计入 Files」的取舍不同：
// 那里数的是「改了多大规模」，这里数的是「动了几个文件」。
func countNumstat(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		// 空行或纯空白不算
		if strings.TrimSpace(f[2]) == "" {
			continue
		}
		n++
	}
	return n
}
