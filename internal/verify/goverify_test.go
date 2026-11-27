package verify

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeModule(t *testing.T, dir, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fixture\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunCatchesBuildError 验证编译错误能被检出，并且定位到 build 阶段。
func TestRunCatchesBuildError(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc main() {\n\tnotDefined()\n}\n")

	res := Run(context.Background(), dir, 90*time.Second)
	if res.OK {
		t.Fatal("编译不过的代码不应该被判定为通过")
	}
	if res.Stage != "build" {
		t.Fatalf("应停在 build 阶段，实际: %s", res.Stage)
	}
	if res.Output == "" {
		t.Fatal("失败时必须给出错误摘要，否则模型无法修正")
	}
}

// TestRunPassesCleanModule 验证健康代码能通过，防止验证器自己报假失败。
func TestRunPassesCleanModule(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc add(a, b int) int { return a + b }\n\nfunc main() { _ = add(1, 2) }\n")

	res := Run(context.Background(), dir, 120*time.Second)
	if !res.OK {
		t.Fatalf("干净代码应通过，实际失败于 %s: %s", res.Stage, res.Output)
	}
}

// TestRunCatchesTestFailure 验证测试失败会被检出，且停在 test 阶段。
func TestRunCatchesTestFailure(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc add(a, b int) int { return a - b }\n\nfunc main() {}\n")
	testSrc := `package main

import "testing"

func TestAdd(t *testing.T) {
	if add(2, 3) != 5 {
		t.Fatalf("add(2,3) = %d, want 5", add(2, 3))
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	res := Run(context.Background(), dir, 120*time.Second)
	if res.OK {
		t.Fatal("测试失败不应判定为通过")
	}
	if res.Stage != "test" {
		t.Fatalf("应停在 test 阶段，实际: %s", res.Stage)
	}
}
