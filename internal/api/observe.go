package api

import (
	"log"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ctxKeyRequestID 是 gin.Context 里存放请求 ID 的键。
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
		c.Header("X-Request-ID", id) // 回写响应头：调用方拿着它就能问「这次为什么慢」
		c.Next()
	}
}

// requestIDFrom 取出当前请求的 ID，供业务日志使用。
func requestIDFrom(c *gin.Context) string {
	if v, ok := c.Get(ctxKeyRequestID); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return "-"
}

// accessLogMiddleware 每个请求打一行日志，顺带喂指标。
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
		log.Printf("http %s %s %d %s req=%s caller=%s ip=%s",
			c.Request.Method, route, code, elapsed.Round(time.Millisecond),
			requestIDFrom(c), caller, c.ClientIP())
	}
}
