package obs

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	r.Export(&b)
	return b.String()
}

// TestCounterAndGauge 覆盖计数与 gauge 的基本语义。
func TestCounterAndGauge(t *testing.T) {
	r := NewRegistry()
	reqs := r.Counter("fixpoint_http_requests_total", "HTTP 请求总数")
	active := r.Gauge("fixpoint_active", "在跑的任务数")

	reqs.Inc("code", "200")
	reqs.Inc("code", "200")
	reqs.Inc("code", "401")
	active.Set(3)
	active.Add(-1)

	out := render(t, r)
	for _, want := range []string{
		`# TYPE fixpoint_http_requests_total counter`,
		`# HELP fixpoint_http_requests_total HTTP 请求总数`,
		`fixpoint_http_requests_total{code="200"} 2`,
		`fixpoint_http_requests_total{code="401"} 1`,
		`fixpoint_active 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q\n---\n%s", want, out)
		}
	}
}

// TestLabelOrderIsNormalized 是这套实现最关键的一条：
// 同一组标签换个顺序必须是同一条序列。
//
// 不归一化的话，`route=x,code=200` 与 `code=200,route=x` 会导出两行
// 标签完全相同的指标，Prometheus 抓取端会整批报错——不是只丢一条。
func TestLabelOrderIsNormalized(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("fixpoint_x_total", "x")

	c.Inc("method", "GET", "route", "/a")
	c.Inc("route", "/a", "method", "GET")

	out := render(t, r)
	if n := strings.Count(out, `fixpoint_x_total{`); n != 1 {
		t.Fatalf("同一组标签应只有一条序列，实际 %d 条:\n%s", n, out)
	}
	if !strings.Contains(out, `fixpoint_x_total{method="GET",route="/a"} 2`) {
		t.Fatalf("标签应按 key 排序且计数为 2:\n%s", out)
	}
}

// TestSummaryEmitsSumAndCount 覆盖耗时汇总。
//
// 只出 _sum 不出 _count 的话，算不出平均值；只出 _count 则算不出总量。
func TestSummaryEmitsSumAndCount(t *testing.T) {
	r := NewRegistry()
	d := r.Summary("fixpoint_latency_seconds", "耗时")
	d.Observe(1500*time.Millisecond, "route", "/a")
	d.Observe(500*time.Millisecond, "route", "/a")

	out := render(t, r)
	for _, want := range []string{
		`# TYPE fixpoint_latency_seconds summary`,
		`fixpoint_latency_seconds_sum{route="/a"} 2.000000`,
		`fixpoint_latency_seconds_count{route="/a"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q\n---\n%s", want, out)
		}
	}
	// HELP/TYPE 只出现一次（_sum 与 _count 归到同一个指标名下）
	if n := strings.Count(out, "# TYPE fixpoint_latency_seconds "); n != 1 {
		t.Fatalf("HELP/TYPE 应只出现一次，实际 %d 次:\n%s", n, out)
	}
}

// TestEscapeLabel 确认标签值里的引号、反斜杠、换行不会破坏格式。
func TestEscapeLabel(t *testing.T) {
	raw := "a\"b\\c\nd"
	want := `a\"b\\c\nd`
	if got := EscapeLabel(raw); got != want {
		t.Fatalf("转义不对:\n got=%s\nwant=%s", got, want)
	}

	r := NewRegistry()
	c := r.Counter("fixpoint_y_total", "y")
	c.Inc("instance", raw) // 传原始值，导出时才转义
	if out := render(t, r); !strings.Contains(out, want) {
		t.Fatalf("导出的标签没被转义:\n%s", out)
	}
}

// TestConcurrentUse 确认并发计数不丢样本也不 panic。
// 指标是在请求路径上打的，必然并发写。
func TestConcurrentUse(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("fixpoint_z_total", "z")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				c.Inc("code", "200")
			}
		}()
	}
	wg.Wait()

	if out := render(t, r); !strings.Contains(out, `fixpoint_z_total{code="200"} 1000`) {
		t.Fatalf("并发计数丢了样本:\n%s", out)
	}
}

// TestWriteTaskStats 与 TestWriteInstanceInfo 覆盖两个共享的展示片段：
// API 与 worker 都要输出它们，放在这个包里就不用两边各写一份。
func TestWriteTaskStats(t *testing.T) {
	var b strings.Builder
	WriteTaskStats(&b, 12, 3, 2)
	out := b.String()

	for _, want := range []string{
		`fixpoint_tasks_total{status="succeeded"} 12`,
		`fixpoint_tasks_total{status="failed"} 3`,
		`fixpoint_tasks_inflight 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q\n---\n%s", want, out)
		}
	}
}

func TestWriteInstanceInfo(t *testing.T) {
	var b strings.Builder
	WriteInstanceInfo(&b, []string{"instance", "a1", "worker", "false"})
	out := b.String()

	if !strings.Contains(out, `fixpoint_instance_info{instance="a1",worker="false"} 1`) {
		t.Fatalf("实例信息不对:\n%s", out)
	}
}
