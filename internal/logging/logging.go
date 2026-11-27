// Package logging 统一日志格式，并把请求/追踪上下文注入每一条日志。
//
// 为什么用 slog 而不是继续 log.Printf：多实例下排查靠的是「按 trace_id 或
// request_id 过滤」，而那要求日志是结构化的。slog 是标准库，零依赖。
//
// 为什么还留一条 log.Printf 的桥：存量调用点有几十处，一次性全改既费时
// 又容易改错。桥接之后它们照样输出 JSON，只是没有字段——新代码用 slog
// 带字段，老代码保持原样，格式却统一了。
package logging

import (
	"context"
	"log"
	"log/slog"
	"os"
	"strings"

	"github.com/liu/codebug/internal/trace"
)

// ctxKeyRequestID 是 context 里存放请求 ID 的键。
type ctxKeyRequestID struct{}

// WithRequestID 把请求 ID 放进 context。
//
// 放在这里而不是 api 包里：日志 handler 要读它，而 api 包会 import logging，
// 反过来就成环了。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKeyRequestID{}, id)
}

// RequestID 取出请求 ID。
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKeyRequestID{}).(string)
	return id
}

// Setup 安装全局 logger。
//
// format：json（默认，给采集端）或 text（本地人看）。
// level：debug / info / warn / error。
func Setup(level, format string) {
	opts := &slog.HandlerOptions{Level: parseLevel(level)}

	var h slog.Handler
	if strings.EqualFold(format, "text") {
		h = slog.NewTextHandler(os.Stderr, opts)
	} else {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}

	logger := slog.New(ctxHandler{Handler: h})
	slog.SetDefault(logger)

	// 存量 log.Printf 走同一个出口：否则一个进程里会同时出现两种格式，
	// 采集端得写两套解析规则。
	log.SetOutput(&bridge{logger: logger})
	log.SetFlags(0) // 时间戳与文件位置由 slog 统一加，避免重复
}

// parseLevel 解析日志级别，非法值回落 info。
func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// ctxHandler 在每条日志上补 trace_id / span_id / request_id。
//
// 这就是「结构化日志」与「分布式追踪」的接缝：业务代码只管 slog.InfoContext，
// 标识由 handler 从 context 里取。埋点位置不用关心追踪，追踪也不用改埋点。
type ctxHandler struct {
	slog.Handler
}

// Handle 实现 slog.Handler。
func (h ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx != nil {
		if ids, ok := trace.FromContext(ctx); ok {
			r.AddAttrs(
				slog.String("trace_id", ids.Trace),
				slog.String("span_id", ids.Span),
			)
		}
		if rid := RequestID(ctx); rid != "" {
			r.AddAttrs(slog.String("request_id", rid))
		}
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs 实现 slog.Handler。
func (h ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return ctxHandler{Handler: h.Handler.WithAttrs(attrs)}
}

// WithGroup 实现 slog.Handler。
func (h ctxHandler) WithGroup(name string) slog.Handler {
	return ctxHandler{Handler: h.Handler.WithGroup(name)}
}

// bridge 把 log.Printf 的输出转成一条 slog 记录。
type bridge struct {
	logger *slog.Logger
}

// Write 实现 io.Writer。
func (b *bridge) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\r\n")
	if msg != "" {
		b.logger.Info(msg)
	}
	return len(p), nil
}
