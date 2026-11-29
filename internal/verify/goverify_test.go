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
//
// 同时锁住一个语义：没有测试的仓库仍算通过（很多项目本来就没有单测），
// 但用例数必须是 0——这个数字是「通过有多硬」的唯一证据，不能凭空是别的值。
func TestRunPassesCleanModule(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc add(a, b int) int { return a + b }\n\nfunc main() { _ = add(1, 2) }\n")

	res := Run(context.Background(), dir, 120*time.Second)
	if !res.OK {
		t.Fatalf("干净代码应通过，实际失败于 %s: %s", res.Stage, res.Output)
	}
	if res.TestsRun != 0 {
		t.Fatalf("没有测试文件时用例数应为 0，实际 %d", res.TestsRun)
	}
}

// TestRunAcceptsLibraryOnlyModule 确认没有 main 包的纯库模块不会被判成编译失败。
//
// 这是 build 阶段指定输出目录时踩到的坑：`go build -o <dir> ./...`
// 在没有任何 main 包时会直接报 "no main packages to build"，
// 于是所有库项目——也就是绝大多数 Go 项目——全部验证失败。
func TestRunAcceptsLibraryOnlyModule(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module lib\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package lib\n\nfunc Add(a, b int) int { return a + b }\n"
	if err := os.WriteFile(filepath.Join(dir, "lib.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	res := Run(context.Background(), dir, 120*time.Second)
	if !res.OK {
		t.Fatalf("纯库模块应通过，实际失败于 %s: %s", res.Stage, res.Output)
	}
}

// TestRunLeavesNoBinaryInRepo 锁住一个语义：验证不能污染被测仓库。
//
// /verify 直接跑在用户原仓库上，所以 build 的产物必须落到临时目录。
// 早先不带 -o 的写法会把 main 包的可执行文件写到仓库根目录，
// 验证一次就污染一次，而且这些文件不在 .gitignore 里时会直接进 diff。
func TestRunLeavesNoBinaryInRepo(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc main() {}\n")

	res := Run(context.Background(), dir, 120*time.Second)
	if !res.OK {
		t.Fatalf("干净模块应通过，实际失败于 %s: %s", res.Stage, res.Output)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch e.Name() {
		case "go.mod", "main.go":
		default:
			t.Fatalf("验证后仓库里不该多出文件，发现 %s", e.Name())
		}
	}
}

// TestRunCountsTests 确认「到底跑了几个用例」被如实统计。
//
// 这个数字没有替代品：成功率统计里，「跑了两百条断言才过」和
// 「仓库没测试、编译过就算过」如果都记成 succeeded，那个成功率就没有意义。
func TestRunCountsTests(t *testing.T) {
	dir := t.TempDir()
	writeModule(t, dir, "package main\n\nfunc add(a, b int) int { return a + b }\n\nfunc main() {}\n")
	testSrc := `package main

import "testing"

func TestOne(t *testing.T) {
	if add(1, 1) != 2 {
		t.Fatal("bad")
	}
}

func TestTwo(t *testing.T) {
	if add(2, 2) != 4 {
		t.Fatal("bad")
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	res := Run(context.Background(), dir, 120*time.Second)
	if !res.OK {
		t.Fatalf("应当通过，实际失败于 %s: %s", res.Stage, res.Output)
	}
	if res.TestsRun != 2 {
		t.Fatalf("应统计到 2 个用例，实际 %d", res.TestsRun)
	}
	if res.TestsFailed != 0 {
		t.Fatalf("不应有失败用例，实际 %d", res.TestsFailed)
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
	if res.TestsRun != 1 || res.TestsFailed != 1 {
		t.Fatalf("应统计到 1 个用例、1 个失败，实际 run=%d failed=%d", res.TestsRun, res.TestsFailed)
	}
}
