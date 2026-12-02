// 指标：进程内注册表与 Prometheus 文本导出。
//
// 为什么手写而不引 prometheus/client_golang：这里只需要十来个指标，引进来
// 要多十几个传递依赖，还得接受它的全局注册表（测试之间会互相污染）。
// 文本格式一共几十行，够用、可控、无依赖。
//
// 为什么单独成包：现在有两个进程要暴露指标——API 实例（HTTP 指标）和
// worker（任务指标）。指标定义留在 api 包里的话，worker 要么复制一份，
// 要么干脆没有。

package obs

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Registry 持有一组指标。零值不可用，用 New 构造。
type Registry struct {
	mu     sync.Mutex
	series map[string]*series
	types  map[string]string // 指标名 → counter / gauge / summary
	helps  map[string]string
}

// series 是一条时间序列（一个指标名 + 一组固定标签）。
type series struct {
	name   string
	labels []string // 已排序的 k,v 对
	value  float64
	count  uint64 // 只用于 summary
}

// New 构造注册表。
func NewRegistry() *Registry {
	return &Registry{
		series: make(map[string]*series),
		types:  make(map[string]string),
		helps:  make(map[string]string),
	}
}

// Counter 是单调递增的计数器。
type Counter struct {
	reg  *Registry
	name string
}

// Gauge 是当前值，可增可减。
type Gauge struct {
	reg  *Registry
	name string
}

// Summary 记录耗时：导出 `_sum` 与 `_count` 两条序列。
type Summary struct {
	reg  *Registry
	name string
}

// Counter 声明一个计数器。help 只在首次声明时生效。
func (r *Registry) Counter(name, help string) *Counter {
	r.declare(name, "counter", help)
	return &Counter{reg: r, name: name}
}

// Gauge 声明一个 gauge。
func (r *Registry) Gauge(name, help string) *Gauge {
	r.declare(name, "gauge", help)
	return &Gauge{reg: r, name: name}
}

// Summary 声明一个耗时汇总。
func (r *Registry) Summary(name, help string) *Summary {
	r.declare(name, "summary", help)
	return &Summary{reg: r, name: name}
}

func (r *Registry) declare(name, typ, help string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.types[name]; ok {
		return // 重复声明忽略，保留第一次的 help
	}
	r.types[name] = typ
	r.helps[name] = help
}

// Inc 计数加一。labels 是 k,v 交替的标签对。
func (c *Counter) Inc(labels ...string) { c.Add(1, labels...) }

// Add 计数加 delta。
func (c *Counter) Add(delta float64, labels ...string) {
	c.reg.accumulate(c.name, delta, labels)
}

// Add 在 gauge 上加减。
func (g *Gauge) Add(delta float64, labels ...string) {
	g.reg.accumulate(g.name, delta, labels)
}

// Set 直接设置 gauge 的值。
func (g *Gauge) Set(v float64, labels ...string) {
	g.reg.set(g.name, v, labels)
}

// Observe 记录一次耗时。
func (s *Summary) Observe(d time.Duration, labels ...string) {
	s.reg.accumulate(s.name+"_sum", d.Seconds(), labels)
	s.reg.observe(s.name+"_count", labels)
}

// accumulate 累加某条序列。
func (r *Registry) accumulate(name string, delta float64, labels []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(name, labels).value += delta
}

// observe 只增加 summary 的样本数（值由 _sum 那条序列承载）。
func (r *Registry) observe(name string, labels []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(name, labels).count++
}

// set 覆盖某条序列。
func (r *Registry) set(name string, v float64, labels []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(name, labels).value = v
}

// get 取出或创建序列。调用方必须已持锁。
func (r *Registry) get(name string, labels []string) *series {
	sorted := normalizeLabels(labels)
	key := name + "\x00" + strings.Join(sorted, "\x00")
	s, ok := r.series[key]
	if !ok {
		s = &series{name: name, labels: sorted}
		r.series[key] = s
	}
	return s
}

// normalizeLabels 把 k,v 对按 key 排序，保证同一组标签永远是同一个序列键。
//
// 不排序的话，`route=x,code=200` 和 `code=200,route=x` 会变成两条序列，
// 导出时就会出现标签重复的行——Prometheus 会整批拒绝。
func normalizeLabels(labels []string) []string {
	if len(labels) < 2 {
		return nil
	}
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(labels)/2)
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, kv{labels[i], labels[i+1]})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].k < pairs[j].k })

	out := make([]string, 0, len(pairs)*2)
	for _, p := range pairs {
		out = append(out, p.k, p.v)
	}
	return out
}

// Export 输出全部指标（Prometheus 文本格式 0.0.4）。
func (r *Registry) Export(w io.Writer) {
	r.mu.Lock()
	rows := make([]series, 0, len(r.series))
	for _, s := range r.series {
		rows = append(rows, *s)
	}
	types := make(map[string]string, len(r.types))
	for k, v := range r.types {
		types[k] = v
	}
	helps := make(map[string]string, len(r.helps))
	for k, v := range r.helps {
		helps[k] = v
	}
	r.mu.Unlock()

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].name != rows[j].name {
			return rows[i].name < rows[j].name
		}
		return strings.Join(rows[i].labels, "\x00") < strings.Join(rows[j].labels, "\x00")
	})

	// 按指标名分组输出 HELP/TYPE，再把该名的所有序列排在一起
	last := ""
	for _, s := range rows {
		// summary 的 _sum/_count 归到主名字上
		base := s.name
		for _, suffix := range []string{"_sum", "_count"} {
			if strings.HasSuffix(base, suffix) {
				base = strings.TrimSuffix(base, suffix)
				break
			}
		}
		if base != last {
			typ := types[base]
			if typ == "" {
				typ = "untyped"
			}
			_, _ = fmt.Fprintf(w, "# HELP %s %s\n", base, helps[base])
			_, _ = fmt.Fprintf(w, "# TYPE %s %s\n", base, typ)
			last = base
		}
		if len(s.labels) == 0 {
			_, _ = fmt.Fprintf(w, "%s %s\n", s.name, formatValue(s))
			continue
		}
		_, _ = fmt.Fprintf(w, "%s{%s} %s\n", s.name, formatLabels(s.labels), formatValue(s))
	}
}

// formatValue 输出数值。
//
// 规则：整数（计数、gauge）不带小数点；秒级的 _sum 固定六位小数——
// 统一成整型会让「耗时 0.4 秒」显示成 0，看起来像没测到。
func formatValue(s series) string {
	if strings.HasSuffix(s.name, "_count") {
		return fmt.Sprint(s.count)
	}
	if strings.HasSuffix(s.name, "_sum") {
		return fmt.Sprintf("%.6f", s.value)
	}
	if s.value == float64(int64(s.value)) {
		return fmt.Sprintf("%d", int64(s.value))
	}
	return fmt.Sprintf("%.6f", s.value)
}

// formatLabels 拼 `k="v",k2="v2"`，并按 Prometheus 规范转义。
func formatLabels(labels []string) string {
	var b strings.Builder
	for i := 0; i+1 < len(labels); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		_, _ = b.WriteString(labels[i])
		_, _ = b.WriteString(`="`)
		_, _ = b.WriteString(EscapeLabel(labels[i+1]))
		_, _ = b.WriteString(`"`)
	}
	return b.String()
}

// WriteTaskStats 输出任务统计。
//
// 放在这个包里而不是 api 里：worker 也要输出它（worker 不接业务 HTTP，
// 但它有自己的指标端口）。两边各写一份的话，迟早一边加了字段另一边没加。
func WriteTaskStats(w io.Writer, succeeded, failed, inflight int64) {
	_, _ = fmt.Fprintln(w, "# HELP fixpoint_tasks_total 已结束的任务数（按结果）")
	_, _ = fmt.Fprintln(w, "# TYPE fixpoint_tasks_total counter")
	_, _ = fmt.Fprintf(w, "fixpoint_tasks_total{status=\"succeeded\"} %d\n", succeeded)
	_, _ = fmt.Fprintf(w, "fixpoint_tasks_total{status=\"failed\"} %d\n", failed)

	_, _ = fmt.Fprintln(w, "# HELP fixpoint_tasks_inflight 还没跑完的任务数（pending + running）")
	_, _ = fmt.Fprintln(w, "# TYPE fixpoint_tasks_inflight gauge")
	_, _ = fmt.Fprintf(w, "fixpoint_tasks_inflight %d\n", inflight)
}

// WriteInstanceInfo 输出实例身份，值恒为 1。
//
// 多实例联调时最常问的一句是「这个指标是哪个实例的、它连没连 Redis」，
// 所以把身份做成指标，而不是让人去翻启动日志。
func WriteInstanceInfo(w io.Writer, labels []string) {
	_, _ = fmt.Fprintln(w, "# HELP fixpoint_instance_info 实例信息，值恒为 1")
	_, _ = fmt.Fprintln(w, "# TYPE fixpoint_instance_info gauge")
	_, _ = fmt.Fprintf(w, "fixpoint_instance_info{%s} 1\n", formatLabels(normalizeLabels(labels)))
}

// EscapeLabel 转义标签值里的反斜杠、引号和换行。
//
// 必须转义：一个带引号的值就能让整份 /metrics 在抓取端解析失败，
// 而那种失败在抓取端只表现为「这一批指标全没了」，极难定位。
func EscapeLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			_, _ = b.WriteString(`\\`)
		case '"':
			_, _ = b.WriteString(`\"`)
		case '\n':
			_, _ = b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
