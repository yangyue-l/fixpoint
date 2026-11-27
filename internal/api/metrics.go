package api

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/store"
)

// httpMetrics 是进程内的 HTTP 计数器。
//
// 为什么不引 prometheus/client_golang：这里只有三个指标，引进来要多十几个
// 传递依赖，还得接受它的全局注册表（测试之间会互相污染）。手写文本格式
// 一共几十行，够用、可控、无依赖。
//
// 它是**每实例**的：worker 不接 HTTP，指标得靠日志看。多实例部署时
// 每个实例各自暴露 /metrics，由 Prometheus 按实例抓取。
type httpMetrics struct {
	mu   sync.Mutex
	reqs map[httpKey]*httpStat
	// durs 单独按 (方法, 路由) 聚合，不含状态码。
	// 不能复用 reqs：同一路由的 200 和 401 会各出一条 _sum/_count，
	// 而 Prometheus 文本格式不允许同一指标出现重复的标签组合——
	// 抓取端会整批报错，而不是只丢一条。
	durs map[durKey]*durStat
}

type httpKey struct {
	Method string
	Route  string
	Code   int
}

type httpStat struct {
	Count uint64
}

type durKey struct {
	Method string
	Route  string
}

type durStat struct {
	Count    uint64
	Duration time.Duration
}

func newHTTPMetrics() *httpMetrics {
	return &httpMetrics{
		reqs: make(map[httpKey]*httpStat),
		durs: make(map[durKey]*durStat),
	}
}

// Observe 记录一次请求。
//
// route 必须是路由模板（gin 的 FullPath），不能是真实路径：
// 用真实路径的话 /tasks/<每个 uuid> 会各生成一条时间序列，几个调用方就能
// 把指标基数撑爆——这是监控里最常见的自伤方式。
func (m *httpMetrics) Observe(method, route string, code int, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	k := httpKey{Method: method, Route: route, Code: code}
	st, ok := m.reqs[k]
	if !ok {
		st = &httpStat{}
		m.reqs[k] = st
	}
	st.Count++

	dk := durKey{Method: method, Route: route}
	ds, ok := m.durs[dk]
	if !ok {
		ds = &durStat{}
		m.durs[dk] = ds
	}
	ds.Count++
	ds.Duration += d
}

// write 输出 HTTP 指标。顺序固定，方便 diff 和肉眼比对。
func (m *httpMetrics) write(w io.Writer) {
	m.mu.Lock()
	rows := make([]struct {
		k httpKey
		s httpStat
	}, 0, len(m.reqs))
	for k, st := range m.reqs {
		rows = append(rows, struct {
			k httpKey
			s httpStat
		}{k, *st})
	}
	durs := make([]struct {
		k durKey
		s durStat
	}, 0, len(m.durs))
	for k, ds := range m.durs {
		durs = append(durs, struct {
			k durKey
			s durStat
		}{k, *ds})
	}
	m.mu.Unlock()

	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].k, rows[j].k
		if a.Route != b.Route {
			return a.Route < b.Route
		}
		if a.Method != b.Method {
			return a.Method < b.Method
		}
		return a.Code < b.Code
	})
	sort.Slice(durs, func(i, j int) bool {
		if durs[i].k.Route != durs[j].k.Route {
			return durs[i].k.Route < durs[j].k.Route
		}
		return durs[i].k.Method < durs[j].k.Method
	})

	fmt.Fprintln(w, "# HELP codebug_http_requests_total HTTP 请求总数（按方法/路由/状态码）")
	fmt.Fprintln(w, "# TYPE codebug_http_requests_total counter")
	for _, it := range rows {
		fmt.Fprintf(w, "codebug_http_requests_total{%s,%s,%s} %d\n",
			label("method", it.k.Method), label("route", it.k.Route),
			label("code", fmt.Sprint(it.k.Code)), it.s.Count)
	}

	fmt.Fprintln(w, "# HELP codebug_http_request_duration_seconds HTTP 请求耗时（summary）")
	fmt.Fprintln(w, "# TYPE codebug_http_request_duration_seconds summary")
	for _, it := range durs {
		l := label("method", it.k.Method) + "," + label("route", it.k.Route)
		fmt.Fprintf(w, "codebug_http_request_duration_seconds_sum{%s} %.6f\n", l, it.s.Duration.Seconds())
		fmt.Fprintf(w, "codebug_http_request_duration_seconds_count{%s} %d\n", l, it.s.Count)
	}
}

// writeTaskMetrics 输出从库里取到的任务统计。
func writeTaskMetrics(w io.Writer, st *store.Stats) {
	fmt.Fprintln(w, "# HELP codebug_tasks_total 已结束的任务数（按结果）")
	fmt.Fprintln(w, "# TYPE codebug_tasks_total counter")
	fmt.Fprintf(w, "codebug_tasks_total{status=\"succeeded\"} %d\n", st.Succeeded)
	fmt.Fprintf(w, "codebug_tasks_total{status=\"failed\"} %d\n", st.Failed)

	fmt.Fprintln(w, "# HELP codebug_tasks_inflight 还没跑完的任务数（pending + running）")
	fmt.Fprintln(w, "# TYPE codebug_tasks_inflight gauge")
	fmt.Fprintf(w, "codebug_tasks_inflight %d\n", st.Inflight)
}

// writeInstanceInfo 输出实例信息，值恒为 1。
//
// 多实例联调时最常问的一句是「这个指标是哪个实例的、它连没连 Redis」，
// 所以把身份做成指标，而不是让人去翻启动日志。
func writeInstanceInfo(w io.Writer, cfg config.Config, bus, locker, queue, cancel, cases string) {
	fmt.Fprintln(w, "# HELP codebug_instance_info 实例信息，值恒为 1")
	fmt.Fprintln(w, "# TYPE codebug_instance_info gauge")
	fmt.Fprintf(w, "codebug_instance_info{%s,%s,%s,%s,%s,%s,%s,%s} 1\n",
		label("instance", cfg.InstanceID),
		label("model", cfg.Model),
		label("worker", fmt.Sprint(cfg.Worker)),
		label("bus", bus),
		label("lock", locker),
		label("queue", queue),
		label("cancel", cancel),
		label("cases", cases),
	)
}

// label 拼一个 `name="value"`，并按 Prometheus 文本格式转义。
//
// 必须转义：一个带引号的 INSTANCE_ID 就能让整份 /metrics 解析失败，
// 而那种失败在抓取端只表现为「这一批指标全没了」，极难定位。
func label(name, value string) string {
	var b strings.Builder
	b.WriteString(name)
	b.WriteString(`="`)
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(`"`)
	return b.String()
}
