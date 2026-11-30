package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
)

func newTestGuard(t *testing.T) (guard, string) {
	t.Helper()
	root := t.TempDir()
	return guard{root: root}, root
}

func run(t *testing.T, it tool.BaseTool, args any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return it.(tool.InvokableTool).InvokableRun(context.Background(), string(raw))
}

// TestGuardRejectsEscape 是安全底线：任何 ../ 越界写法都必须在工具层被拒绝。
func TestGuardRejectsEscape(t *testing.T) {
	g, _ := newTestGuard(t)

	cases := []string{"../outside.txt", "a/../../outside.txt", `..\..\windows`}
	for _, c := range cases {
		if _, err := g.resolve(c); err == nil {
			t.Errorf("路径 %q 应当被拒绝，实际通过了", c)
		}
	}
	if _, err := g.resolve("internal/ok.go"); err != nil {
		t.Errorf("工作目录内的合法路径被误拒: %v", err)
	}
}

// TestEditFileRejectsTestFile 是防作弊底线：
// 默认不允许 agent 改 *_test.go，否则「把测试改成期望值」就能骗过整个验证闭环。
func TestEditFileRejectsTestFile(t *testing.T) {
	g, root := newTestGuard(t)
	target := filepath.Join(root, "foo_test.go")
	if err := os.WriteFile(target, []byte("package foo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := run(t, newEditFile(g, false), editFileArgs{
		Path:      "foo_test.go",
		OldString: "package foo",
		NewString: "package bar",
	})
	if err == nil {
		t.Fatal("默认配置下修改测试文件必须被拒绝")
	}
	if !strings.Contains(err.Error(), "禁止修改测试文件") {
		t.Errorf("错误信息应说明原因，实际: %v", err)
	}
}

// TestEditFileRequiresUniqueMatch 验证重复匹配会被拒绝，避免改错位置。
func TestEditFileRequiresUniqueMatch(t *testing.T) {
	g, root := newTestGuard(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"),
		[]byte("package a\n\nvar x = 1\nvar y = dup\nvar z = dup\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := run(t, newEditFile(g, false), editFileArgs{
		Path:      "a.go",
		OldString: "var x = 1",
		NewString: "var x = 2",
	})
	// "var x = 1" 只出现一次，应当成功
	if err != nil {
		t.Fatalf("唯一匹配应当成功: %v", err)
	}

	_, err = run(t, newEditFile(g, false), editFileArgs{
		Path:      "a.go",
		OldString: "dup",
		NewString: "single",
	})
	if err == nil {
		t.Fatal("多处匹配时必须拒绝，否则会改错位置")
	}
}

// TestRunCmdRejectsShellMeta 验证命令串联符号被明确拒绝。
// 实跑时模型真的写过 "go build ./... && go test ./..."，
// 不拦的话它会在报错里反复摸索，白烧几轮。
func TestRunCmdRejectsShellMeta(t *testing.T) {
	g, _ := newTestGuard(t)
	it := newRunCmd(g)
	for _, c := range []string{
		"go build ./... && go test ./...",
		"go test ./... | head -20",
		"go build ./... > out.txt",
		"go build `whoami`",
		"go test ./... ; rm -rf /",
	} {
		if _, err := run(t, it, runCmdArgs{Cmd: c}); err == nil {
			t.Errorf("含 shell 元字符的命令 %q 应被拒绝", c)
		}
	}
	if _, err := run(t, it, runCmdArgs{Cmd: "go build ./..."}); err != nil {
		t.Errorf("正常命令被误拒: %v", err)
	}
}

// TestRunCmdWhitelist 验证命令白名单：危险命令一个都不能过。
func TestRunCmdWhitelist(t *testing.T) {
	blocked := []string{
		"rm -rf /", "curl http://x", "sh -c whoami", "powershell -c dir",
		"go install example.com/x@latest", "git push", "del /s /q",
	}
	for _, c := range blocked {
		if allowed(c) {
			t.Errorf("危险命令 %q 不应通过白名单", c)
		}
	}
	permitted := []string{"go build ./...", "go test ./...", "go vet ./...", "git diff", "gofmt -l ."}
	for _, c := range permitted {
		if !allowed(c) {
			t.Errorf("合法命令 %q 被白名单误拦", c)
		}
	}
}

// TestTruncateKeepsUTF8Valid 锁住工具输出的截断边界：
// 截断点落在中文/emoji 中间时不能产出非法 UTF-8。
func TestTruncateKeepsUTF8Valid(t *testing.T) {
	// "你" 占 3 字节，max=4 落在「好」的中间
	got := truncate("你好世界", 4)
	if !utf8.ValidString(got) {
		t.Fatalf("截断后不是合法 UTF-8: %q", got)
	}
	if !strings.HasPrefix(got, "你") {
		t.Fatalf("应保留完整的第一个字，实际 %q", got)
	}
	if !strings.Contains(got, "输出已截断") {
		t.Fatalf("截断后应带提示，实际 %q", got)
	}
}
