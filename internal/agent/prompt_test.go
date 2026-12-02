package agent

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/liu/fixpoint/internal/config"
)

// TestBuildUserPromptWithoutHints 覆盖没有历史案例时的 prompt。
//
// 这个分支是常态（案例库没启用、或没召回到足够相似的），
// 一旦混进「历史案例」小节，模型就会去找根本不存在的参考。
func TestBuildUserPromptWithoutHints(t *testing.T) {
	got := buildUserPrompt("折扣边界判断错", nil)

	if !strings.Contains(got, "折扣边界判断错") {
		t.Fatal("prompt 里必须有问题描述")
	}
	if strings.Contains(got, "历史相似案例") {
		t.Fatalf("没有提示时不该出现案例小节:\n%s", got)
	}
	// 验收要求是「判定权在 verify」这条铁律在 prompt 里的投影，不能少
	for _, want := range []string{"go build ./...", "go test ./...", "不要动测试文件"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少验收要求 %q:\n%s", want, got)
		}
	}
}

// TestBuildUserPromptWithHints 覆盖注入了历史案例的 prompt。
//
// 关键不是「把案例塞进去」，而是塞进去的同时说清「别照抄」：
// 案例来自别的仓库，照抄补丁必然错。
func TestBuildUserPromptWithHints(t *testing.T) {
	hints := []Hint{
		{
			Problem: "满 200 没有减 30",
			Summary: "把 > 改成 >=",
			Diff:    "-case total > 200:\n+case total >= 200:",
			Score:   0.733,
		},
		{
			Problem: "空指针 panic",
			Summary: "加 nil 判断",
			Score:   0.62,
		},
	}
	got := buildUserPrompt("折扣临界值判断错", hints)

	for _, want := range []string{
		"历史相似案例",
		"相似度 0.73",
		"满 200 没有减 30",
		"把 > 改成 >=",
		"-case total > 200:",
		"不要照抄",
		"动手前必须自己读一遍当前代码确认",
		"相似度 0.62",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("prompt 里缺少 %q:\n%s", want, got)
		}
	}
	// 顺序也要对：先问题，再案例，最后验收要求
	if strings.Index(got, "问题描述") > strings.Index(got, "历史相似案例") {
		t.Fatal("案例小节应该在问题描述之后")
	}
	if strings.Index(got, "历史相似案例") > strings.Index(got, "验收要求") {
		t.Fatal("验收要求应该在最后")
	}
}

// TestBuildUserPromptSkipsEmptyHintFields 确认空的结论/补丁不会留下空小节。
// 空小节会让模型以为「当时什么都没写」，反而降低对案例的信任。
func TestBuildUserPromptSkipsEmptyHintFields(t *testing.T) {
	got := buildUserPrompt("问题", []Hint{{Problem: "只有问题", Score: 0.7}})

	if strings.Contains(got, "当时的结论：") {
		t.Fatalf("结论为空时不该输出这一行:\n%s", got)
	}
	if strings.Contains(got, "当时的补丁：") {
		t.Fatalf("补丁为空时不该输出这一行:\n%s", got)
	}
	if !strings.Contains(got, "只有问题") {
		t.Fatal("问题本身必须保留")
	}
}

// TestBuildUserPromptTruncatesLongHint 确认超长案例被截断。
//
// 不截断的后果不是「prompt 长一点」，而是把上下文挤爆，
// 模型反而看不到真正要修的那个问题。
func TestBuildUserPromptTruncatesLongHint(t *testing.T) {
	huge := strings.Repeat("很长的历史描述", 500) // 3500 字节，超过 400/1200 的上限
	got := buildUserPrompt("问题", []Hint{{
		Problem: huge,
		Summary: huge,
		Diff:    huge,
		Score:   0.9,
	}})

	if len(got) > 6000 {
		t.Fatalf("prompt 应该被截断到合理长度，实际 %d 字节", len(got))
	}
	if !strings.Contains(got, "已截断") {
		t.Fatal("截断处应有明确标记")
	}
}

// TestClipKeepsShortString 确认短字符串原样返回（不要在没超限时加标记）。
func TestClipKeepsShortString(t *testing.T) {
	if got := clip("短", 10); got != "短" {
		t.Fatalf("没超限不该改动，实际 %q", got)
	}
	if got := clip("0123456789ab", 10); !strings.HasSuffix(got, "...(已截断)") {
		t.Fatalf("超限应截断并标记，实际 %q", got)
	}
}

// TestClipDoesNotSplitRune 确认截断不会把多字节字符劈成两半。
//
// 按字节硬切会产出非法 UTF-8，那段内容会原样进 prompt 发给模型——
// 轻则浪费 token，重则让模型把乱码当成代码内容。
func TestClipDoesNotSplitRune(t *testing.T) {
	s := strings.Repeat("错", 10) // 每个字 3 字节，共 30 字节
	got := clip(s, 10)           // 10 不是 3 的倍数，必然落在字符中间

	if !utf8.ValidString(got) {
		t.Fatalf("截断后不是合法 UTF-8: %q", got)
	}
	if strings.Contains(got, "\ufffd") {
		t.Fatalf("出现了替换字符: %q", got)
	}
}

// TestEngineModel 确认 CLI 展示用的模型名来自配置。
func TestEngineModel(t *testing.T) {
	e := New(config.Config{Model: "test-model"})
	if e.Model() != "test-model" {
		t.Fatalf("模型名不对: %q", e.Model())
	}
}
