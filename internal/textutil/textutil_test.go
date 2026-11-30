package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCutNeverSplitsRunes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "ASCII", in: "abcdef", max: 3, want: "abc"},
		{name: "短于上限原样返回", in: "abc", max: 10, want: "abc"},
		{name: "正好在字符边界", in: "你好", max: 3, want: "你"},
		// "你" 占 3 字节，max=4 落在「好」的中间，必须退回到第 3 字节
		{name: "中文中间", in: "你好世界", max: 4, want: "你"},
		// emoji 占 4 字节，max=3 落在 emoji 中间，必须退回到 "a"
		{name: "emoji 中间", in: "a😀b", max: 3, want: "a"},
		{name: "零上限", in: "abc", max: 0, want: ""},
		{name: "负上限", in: "abc", max: -1, want: ""},
		// 上限小于一个字符的字节数时只能返回空串，不能切出半个字符
		{name: "不足一个字符", in: "你", max: 2, want: ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Cut(c.in, c.max)
			if got != c.want {
				t.Fatalf("Cut(%q, %d) = %q，期望 %q", c.in, c.max, got, c.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("Cut(%q, %d) 产出了非法 UTF-8: %q", c.in, c.max, got)
			}
			if len(got) > c.max && c.max > 0 {
				t.Fatalf("Cut 结果长度 %d 超过上限 %d", len(got), c.max)
			}
		})
	}
}

// TestCutKeepsLongTextValid 用一段真实的中英混排内容扫一遍所有切点，
// 确保任意 max 都不会切出非法 UTF-8。
func TestCutKeepsLongTextValid(t *testing.T) {
	text := strings.Repeat("修复 bug 时不要动测试文件😀", 20)
	for max := 0; max <= len(text)+2; max++ {
		if got := Cut(text, max); !utf8.ValidString(got) {
			t.Fatalf("max=%d 时产出了非法 UTF-8: %q", max, got)
		}
	}
}
