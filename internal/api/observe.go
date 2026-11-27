package api

import (
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/liu/codebug/internal/logging"
	"github.com/liu/codebug/internal/trace"
)

// ctxKeyRequestID 是 gin.Context 里存放请求 ID 的键（同时也会进 request context，
// 供日志 handler 读取）。
const ctxKeyRequestID = "codebug.request_id"

// requestIDMiddleware 给每个请求分配一个可追踪的 ID。
//
// 为什么需要：一次任务会横跨 API 实例 → RabbitMQ → worker → 模型 → 另一个实例的 SSE。
// 日志里没有统一 ID 的话，排查一次跨实例请求只能靠时间戳猜。
// 客户端自带的 `X-Request-ID` 直接沿用，这样前端上报的错误和后端日志能对上。
func (s *Server) requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if id == "" {
			id = uuid.NewString()[:8] // 8 位足够在单机日志里唯一定位，又不至于刷屏
		}
		c.Set(ctxKeyRequestID, id)
		// 同时塞进 request context：日志 handler 是从 context 里取这些标识的，
		// 只放 gin.Context 的话 slog 看不见。
		c.Request = c.Request.WithContext(logging.WithRequestID(c.Request.Context(), id))
		c.Header("X-Request-ID", id) // 回写响应头：调用方拿着它就能问「这次为什么慢」
		c.Next()
	}
}

// traceMiddleware 接上（或新开）一条追踪链路。
//
// 上游带了 `traceparent` 就沿用它的 trace_id，没有就新开一条。
// 这里不产生日志——一次 HTTP 请求的痕迹由访问日志记录，多打一行只会翻倍噪音；
// 真正需要 span 的是任务执行那种跨实例、耗时以分钟计的工作。
func (s *Server) traceMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, tp := trace.Continue(c.Request.Context(), c.GetHeader("traceparent"))
		c.Request = c.Request.WithContext(ctx)
		// 回写 traceparent：调用方拿它就能在日志里找到整条链路，
		// 也是把「我这次请求」和「它触发的任务」对上号的唯一凭据。
		c.Header("traceparent", tp)
		c.Next()
	}
}

// accessLogMiddleware 每个请求打一行结构化日志，顺带喂指标。
//
// 放在最外层（Recovery 之后、鉴权之前）：这样 401 / 429 / 404 也会被记录和计数。
// 只记录成功请求的话，「谁在被刷」这种问题永远查不出来。
func (s *Server) accessLogMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		route := c.FullPath()
		if route == "" {
			// 404 时 FullPath 为空。用真实路径当标签会让指标基数被扫描器打爆，
			// 所以统一归到一个桶里。
			route = "unmatched"
		}

		// 探针和指标抓取本身不进日志也不计数：它们按秒级频率重复，
		// 会把真正有用的请求淹掉，还会让 QPS 曲线变成一条假的高位线。
		if route == "/healthz" || route == "/metrics" {
			return
		}

		code := c.Writer.Status()
		elapsed := time.Since(start)
		s.metrics.Observe(c.Request.Method, route, code, elapsed)

		caller := "-"
		if k, ok := identityFrom(c); ok {
			caller = k.Name
		}
		// trace_id / span_id / request_id 由 logging 的 handler 从 context 自动补，
		// 这里只管业务字段。
		slog.InfoContext(c.Request.Context(), "http",
			slog.String("method", c.Request.Method),
			slog.String("route", route),
			slog.Int("status", code),
			slog.Int64("duration_ms", elapsed.Milliseconds()),
			slog.String("caller", caller),
			slog.String("ip", c.ClientIP()),
		)
	}
}
