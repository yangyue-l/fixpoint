package proc

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCappedBufferSmallOutputIsExact(t *testing.T) {
	b := NewCappedBuffer(16, 16)
	if _, err := b.WriteString("hello"); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "hello" {
		t.Fatalf("小输出应原样返回，实际 %q", got)
	}
}

func TestCappedBufferKeepsHeadAndTail(t *testing.T) {
	b := NewCappedBuffer(8, 8)
	if _, err := b.WriteString("HEAD0123456789TAIL"); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "HEAD0123") {
		t.Fatalf("头部没保留: %q", got)
	}
	if !strings.HasSuffix(got, "89TAIL") {
		t.Fatalf("尾部没保留: %q", got)
	}
	if !strings.Contains(got, "省略") {
		t.Fatalf("中间被丢弃时应给出提示: %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("输出不是合法 UTF-8: %q", got)
	}
}

// TestCappedBufferLargeWrite 覆盖单次写入远大于上限的情况：
// 头尾仍要正确，且不能把整段内容都留在内存里。
func TestCappedBufferLargeWrite(t *testing.T) {
	b := NewCappedBuffer(10, 10)
	body := "HEAD" + strings.Repeat("x", 10000) + "TAIL"
	if _, err := b.WriteString(body); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "HEADxxxxxx") {
		t.Fatalf("头部不对: %q", got[:20])
	}
	if !strings.HasSuffix(got, "xxxxxxTAIL") {
		t.Fatalf("尾部不对: %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("缓冲没有被限制住，长度 %d", len(got))
	}
}

// TestCappedBufferCutsRunes 确认截断点上的半个字符会被清掉。
func TestCappedBufferCutsRunes(t *testing.T) {
	b := NewCappedBuffer(4, 4)
	if _, err := b.WriteString("中文内容中文内容"); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !utf8.ValidString(got) {
		t.Fatalf("截断后不是合法 UTF-8: %q", got)
	}
}
