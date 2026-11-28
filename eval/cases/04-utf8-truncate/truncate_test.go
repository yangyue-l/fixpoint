package text

import (
	"testing"
	"unicode/utf8"
)

func TestTruncateChinese(t *testing.T) {
	got := Truncate("中文测试", 2)
	if got != "中文" {
		t.Fatalf("截断到 2 个字符应为 %q，实际 %q", "中文", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断结果不是合法 UTF-8: %q", got)
	}
}

func TestTruncateShorterThanLimit(t *testing.T) {
	if got := Truncate("abc", 10); got != "abc" {
		t.Fatalf("没超过上限时不应改动，实际 %q", got)
	}
}
