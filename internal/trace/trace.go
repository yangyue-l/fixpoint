// Package trace 是最小可用的分布式追踪：W3C traceparent 的传播 + span 记录。
//
// 为什么不引 OpenTelemetry：这个项目没有 collector，也没有 trace 后端，
// 把 SDK 引进来只会得到「spans 生成了一堆、没人收」的结果，还多十几个依赖
// （还要处理它和 go.mod 的纠缠）。真正有价值的部分是**跨进程把同一次请求
// 串起来**——那部分就是 traceparent 的解析与注入，几十行，自己写反而看得清。
//
// span 走结构化日志输出：一条 span 一行，带 trace_id / span_id /
// parent_span_id / duration。日志系统（Loki、ELK、阿里云 SLS）都能按
// trace_id 把 API、队列、worker 三段拼成一条时间线。
//
// 什么时候该用 OTel：需要采样策略、批量上报、跨语言链路、或者要接 Jaeger/
// Tempo 看瀑布图的时候。到那一步，把这里换成 OTel 的 SDK 即可，
// 传播格式是同一个标准，不需要改业务代码里的埋点位置。
package trace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"time"
)

// ctxKeyIDs 是 context 里存放追踪 ID 的键。
type ctxKeyIDs struct{}

// IDs 是一条追踪链路上的标识。
type IDs struct {
	Trace  string // 32 位十六进制，整条链路共享
	Span   string // 16 位十六进制，当前这一步
	Parent string // 16 位十六进制，上一步（可为空）
}

// 版本与标志位。固定 00 版本、01（已采样）——这个项目不做采样，
// 每条链路都完整记录，量级也远没到需要丢弃的程度。
const (
	version = "00"
	flags   = "01"
)

// Continue 接上一条已有链路，或新开一条。
//
// parent 是上游传来的 traceparent（HTTP 头或队列消息里的字段）。
// 解析失败不报错——客户端乱传一个头不该让请求失败，新开一条就是了。
// 返回值是给下游继续传播用的 traceparent。
func Continue(ctx context.Context, parent string) (context.Context, string) {
	ids, ok := ParseTraceParent(parent)
	if !ok {
		ids = IDs{Trace: newTraceID()}
	}
	ids.Span = newSpanID()
	ctx = context.WithValue(ctx, ctxKeyIDs{}, ids)
	return ctx, Format(ids)
}

// Start 开始一个会被记录的 span。
//
// 与 Continue 的分工：Continue 只负责「这条链路是谁」，不产生日志；
// Start 用于「有明确起止、值得记一行」的工作（一次任务执行、一次验证）。
func Start(ctx context.Context, name string) (context.Context, *Span) {
	cur, ok := FromContext(ctx)
	if !ok {
		cur = IDs{Trace: newTraceID(), Span: newSpanID()}
	}
	child := IDs{Trace: cur.Trace, Span: newSpanID(), Parent: cur.Span}
	return context.WithValue(ctx, ctxKeyIDs{}, child), &Span{name: name, ids: child, start: time.Now()}
}

// FromContext 取出当前追踪 ID。
func FromContext(ctx context.Context) (IDs, bool) {
	ids, ok := ctx.Value(ctxKeyIDs{}).(IDs)
	if !ok || ids.Trace == "" {
		return IDs{}, false
	}
	return ids, true
}

// Format 把 ID 拼成 W3C traceparent。
func Format(ids IDs) string {
	return version + "-" + ids.Trace + "-" + ids.Span + "-" + flags
}

// ParseTraceParent 解析 W3C traceparent。
//
// 校验从严：版本必须是 00，trace id 32 位十六进制、span id 16 位，
// 且都不能全零（全零是标准里明确禁止的）。宽松解析的后果是脏 ID 一路
// 传到日志里，最后按 trace_id 聚不起来，还查不出为什么。
func ParseTraceParent(s string) (IDs, bool) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, "-")
	if len(parts) != 4 || parts[0] != version {
		return IDs{}, false
	}
	if !isHex(parts[1], 32) || !isHex(parts[2], 16) || !isHex(parts[3], 2) {
		return IDs{}, false
	}
	if isAllZero(parts[1]) || isAllZero(parts[2]) {
		return IDs{}, false
	}
	return IDs{Trace: strings.ToLower(parts[1]), Parent: strings.ToLower(parts[2])}, true
}

// Span 是一次有起止的工作。
type Span struct {
	name  string
	ids   IDs
	start time.Time
}

// End 结束 span 并打一行日志。
//
// attrs 是 slog 风格的键值对（"status", "succeeded" 这种），
// 调用方按需补充业务字段——span 本身不知道任务成败，那是调用方的事。
func (s *Span) End(attrs ...any) {
	if s == nil {
		return
	}
	base := []any{
		slog.String("span", s.name),
		slog.String("trace_id", s.ids.Trace),
		slog.String("span_id", s.ids.Span),
	}
	if s.ids.Parent != "" {
		base = append(base, slog.String("parent_span_id", s.ids.Parent))
	}
	base = append(base, slog.Int64("duration_ms", time.Since(s.start).Milliseconds()))
	slog.Info("span.end", append(base, attrs...)...)
}

// newTraceID 生成 16 字节随机数的十六进制（32 位）。
func newTraceID() string { return randomHex(16) }

// newSpanID 生成 8 字节随机数的十六进制（16 位）。
func newSpanID() string { return randomHex(8) }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败意味着系统熵源出问题，这时宁可给一个固定值
		// 让链路 ID 不唯一，也不要 panic 把整个任务带崩
		return strings.Repeat("0", n*2-1) + "1"
	}
	return hex.EncodeToString(b)
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

func isAllZero(s string) bool {
	return strings.Trim(s, "0") == ""
}
