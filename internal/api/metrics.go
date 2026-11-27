package api

import (
	"strconv"
	"time"

	"github.com/liu/codebug/internal/metrics"
)

// httpMetrics 是 API 侧的指标句柄。
//
// 实现搬到了 internal/metrics（worker 也要暴露指标，指标定义不能只活在 api 里），
// 这里只保留「API 该打哪些点」这件事。
type httpMetrics struct {
	reg      *metrics.Registry
	requests *metrics.Counter
	duration *metrics.Summary
}

func newHTTPMetrics(reg *metrics.Registry) *httpMetrics {
	if reg == nil {
		reg = metrics.New() // 单测里不需要外部注册表
	}
	return &httpMetrics{
		reg:      reg,
		requests: reg.Counter("codebug_http_requests_total", "HTTP 请求总数（按方法/路由/状态码）"),
		duration: reg.Summary("codebug_http_request_duration_seconds", "HTTP 请求耗时"),
	}
}

// Observe 记录一次请求。
//
// route 必须是路由模板（gin 的 FullPath），不能是真实路径：
// 用真实路径的话 /tasks/<每个 uuid> 会各生成一条时间序列，几个调用方就能
// 把指标基数撑爆——这是监控里最常见的自伤方式。
//
// 耗时**不带状态码**：同一路由的 200 和 401 会各出一条 _sum/_count，
// 标签组合重复，Prometheus 抓取端会整批报错（不是只丢一条）。
// 状态码只留在计数里，排障时看「谁在被刷」够用了。
func (m *httpMetrics) Observe(method, route string, code int, d time.Duration) {
	m.requests.Inc("method", method, "route", route, "code", strconv.Itoa(code))
	m.duration.Observe(d, "method", method, "route", route)
}
