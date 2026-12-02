package proc

import (
	"fmt"
	"strings"
	"sync"
)

// CappedBuffer 是有上限的输出缓冲：保留开头 headMax 字节和结尾 tailMax 字节，
// 中间部分直接丢弃。
//
// 为什么头尾都要：go build 的报错常在开头（包名、第一个错误），
// 而测试失败摘要往往在结尾；只留一边都会丢掉关键信息。
// 写入过程中内存占用被限制在 headMax+tailMax，不会随着命令输出增长。
type CappedBuffer struct {
	mu       sync.Mutex
	head     []byte
	headMax  int
	tail     []byte // 固定长度环形缓冲，存「head 之后」的最后 tailMax 字节
	tailPos  int
	tailFull bool
	tailMax  int
	total    int64
}

// NewCappedBuffer 创建有上限的缓冲。headMax / tailMax 为 0 表示不保留该部分。
func NewCappedBuffer(headMax, tailMax int) *CappedBuffer {
	if headMax < 0 {
		headMax = 0
	}
	if tailMax < 0 {
		tailMax = 0
	}
	return &CappedBuffer{
		headMax: headMax,
		tailMax: tailMax,
		tail:    make([]byte, tailMax),
	}
}

// Write 实现 io.Writer。
func (b *CappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(p)
	b.total += int64(n)

	// 先填头部；头部满了之后剩下的才进尾部环形缓冲。
	if len(b.head) < b.headMax {
		take := b.headMax - len(b.head)
		if take > len(p) {
			take = len(p)
		}
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if b.tailMax > 0 {
		for len(p) > 0 {
			copied := copy(b.tail[b.tailPos:], p)
			b.tailPos = (b.tailPos + copied) % b.tailMax
			if b.tailPos == 0 {
				b.tailFull = true
			}
			p = p[copied:]
		}
	}
	return n, nil
}

// WriteString 实现 io.StringWriter，避免调用方反复做 []byte 转换。
func (b *CappedBuffer) WriteString(s string) (int, error) {
	return b.Write([]byte(s))
}

// String 返回「头部 + 省略提示 + 尾部」。
//
// 被丢弃的字节数按实际保留量计算，避免「总量还没超过上限」时误报省略。
// 最后用 ToValidUTF8 清掉截断点上的半个字符：这段内容会进日志和模型上下文，
// 非法 UTF-8 既浪费 token 也可能被当成代码。
func (b *CappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	var tail []byte
	if b.tailMax > 0 {
		if b.tailFull {
			tail = make([]byte, 0, b.tailMax)
			tail = append(tail, b.tail[b.tailPos:]...)
			tail = append(tail, b.tail[:b.tailPos]...)
		} else {
			tail = b.tail[:b.tailPos]
		}
	}

	var sb strings.Builder
	_, _ = sb.Write(b.head)
	if dropped := b.total - int64(len(b.head)) - int64(len(tail)); dropped > 0 {
		_, _ = fmt.Fprintf(&sb, "\n...（输出过大，中间省略 %d 字节）\n", dropped)
	}
	_, _ = sb.Write(tail)
	return strings.ToValidUTF8(sb.String(), "")
}
