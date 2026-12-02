package api

import (
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/liu/fixpoint/internal/auth"
)

// ctxKeyIdentity 是 gin.Context 里存放调用方身份的键。
const ctxKeyIdentity = "fixpoint.identity"

// identityFrom 取出当前请求的调用方身份。鉴权关闭时返回 false。
func identityFrom(c *gin.Context) (auth.Key, bool) {
	v, ok := c.Get(ctxKeyIdentity)
	if !ok {
		return auth.Key{}, false
	}
	k, ok := v.(auth.Key)
	return k, ok
}

// extractSecret 从请求头里取密钥，支持两种常见写法：
// `Authorization: Bearer <key>` 与 `X-API-Key: <key>`。
func extractSecret(c *gin.Context) string {
	if h := c.GetHeader("Authorization"); h != "" {
		const prefix = "bearer "
		if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
			return strings.TrimSpace(h[len(prefix):])
		}
	}
	return strings.TrimSpace(c.GetHeader("X-API-Key"))
}

// authMiddleware 校验 API Key。
//
// 顺序很关键：鉴权必须排在限流之前。反过来的话，未认证请求也会消耗配额，
// 攻击者不带密钥就能把合法调用方的桶打空——限流反而成了放大器。
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.keys.Len() == 0 {
			c.Next() // 未配置鉴权，启动时已告警
			return
		}
		key, ok := s.keys.Lookup(extractSecret(c))
		if !ok {
			// 401 而不是 403：调用方还没证明自己是谁
			c.Header("WWW-Authenticate", `Bearer realm="fixpoint"`)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "缺少或无效的 API Key"})
			return
		}
		c.Set(ctxKeyIdentity, key)
		c.Next()
	}
}

// rateLimitMiddleware 按调用方做令牌桶限流。
//
// 两个桶而不是一个：`POST /tasks` 一次要起 worktree 并编译整个仓库，
// 和「查一下任务列表」根本不是一个量级的成本。共用一个桶的话，
// 前端轮询几次就把提交额度吃光了。
func (s *Server) rateLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		key, ok := identityFrom(c)
		if !ok {
			c.Next() // 未启用鉴权时不限流（没有调用方身份可依附）
			return
		}

		scope, limit := "api", key.RPM
		if limit <= 0 {
			limit = s.cfg.RateLimitRPM
		}
		if c.Request.Method == http.MethodPost && c.FullPath() == "/api/v1/tasks" {
			scope, limit = "task", key.TaskRPM
			if limit <= 0 {
				limit = s.cfg.TaskRateLimitRPM
			}
		}

		// 桶名用调用方名字：换密钥不该重置配额（轮换过渡期新旧两把密钥
		// 指向同一个调用方，共用同一份额度）
		allowed, wait, err := s.limiter.Allow(c.Request.Context(), scope+":"+key.Name, limit)
		if err != nil {
			// 限流器故障时放行并告警：可用性优先。
			// 反过来「失败即拒绝」的话，Redis 抖一下整个 API 就全 503 了。
			log.Printf("限流器异常，本次放行: %v", err)
			c.Next()
			return
		}
		if !allowed {
			secs := int(math.Ceil(wait.Seconds()))
			if secs < 1 {
				secs = 1
			}
			c.Header("Retry-After", strconv.Itoa(secs))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":          "请求过于频繁",
				"retry_after_ms": wait.Milliseconds(),
			})
			return
		}
		c.Next()
	}
}
