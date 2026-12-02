package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/obs"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/store"
)

func newObserveServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	return New(config.Config{Model: "test-model", InstanceID: "inst-a", MaxWorkers: 1}, Deps{
		Store:  store.NewMemory(),
		Bus:    broker.NewLocal(),
		Locker: coord.NewLocalLocker(),
		Queue:  queue.NewLocal(1, 0),
	})
}

// TestRequestIDGenerated 确认没带请求 ID 的请求会被分配一个并回写。
//
// 没有这个头的话，一次跨实例请求的日志根本串不起来——
// 排查时只能靠时间戳猜，而时间戳在并发下几乎没用。
func TestRequestIDGenerated(t *testing.T) {
	srv := newObserveServer(t)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/stats", nil))

	got := w.Header().Get("X-Request-ID")
	if got == "" {
		t.Fatal("响应里应该有 X-Request-ID")
	}
	if len(got) != 8 {
		t.Fatalf("自动生成的 ID 应为 8 位，实际 %q", got)
	}
}

// TestRequestIDEchoed 确认调用方自带的 ID 会被沿用。
// 这样前端上报的错误能和后端日志对上，不用再让用户报时间点。
func TestRequestIDEchoed(t *testing.T) {
	srv := newObserveServer(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/stats", nil)
	req.Header.Set("X-Request-ID", "abc12345")
	srv.Router().ServeHTTP(w, req)

	if got := w.Header().Get("X-Request-ID"); got != "abc12345" {
		t.Fatalf("应沿用调用方的请求 ID，实际 %q", got)
	}
}

// TestMetricsExposition 检查 /metrics 的文本格式与关键指标。
func TestMetricsExposition(t *testing.T) {
	srv := newObserveServer(t)
	router := srv.Router()

	// 打两个接口，让计数器有内容
	for i := 0; i < 2; i++ {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/tasks", nil))
	}
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/stats", nil))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("Content-Type 应是 text/plain，实际 %q", ct)
	}

	body := w.Body.String()
	wants := []string{
		// 计数按路由模板聚合，而不是按真实路径
		`fixpoint_http_requests_total{code="200",method="GET",route="/api/v1/tasks"} 2`,
		`fixpoint_http_requests_total{code="200",method="GET",route="/api/v1/stats"} 1`,
		`fixpoint_http_request_duration_seconds_count{method="GET",route="/api/v1/tasks"} 2`,
		// 任务统计来自存储层
		`fixpoint_tasks_total{status="succeeded"} 0`,
		`fixpoint_tasks_inflight 0`,
		// 实例身份，多实例联调靠它对号
		`instance="inst-a"`,
		`bus="local"`,
	}
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("指标里缺少 %q\n---\n%s", want, body)
		}
	}

	// 探针与抓取本身不该进指标，否则 QPS 曲线永远是一条假的高位线
	if strings.Contains(body, `route="/healthz"`) || strings.Contains(body, `route="/metrics"`) {
		t.Error("healthz / metrics 不该被计数")
	}
}

// TestMetricsUnknownRouteBucketed 确认 404 的任意路径不会各占一条时间序列。
// 不归桶的话，一个扫描器扫几千个路径就能把指标基数打爆。
func TestMetricsUnknownRouteBucketed(t *testing.T) {
	srv := newObserveServer(t)
	router := srv.Router()

	for _, p := range []string{"/nope/1", "/nope/2", "/nope/3"} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()

	if !strings.Contains(body, `fixpoint_http_requests_total{code="404",method="GET",route="unmatched"} 3`) {
		t.Fatalf("未匹配路由应归到 unmatched 桶，实际:\n%s", body)
	}
	if strings.Contains(body, "/nope/1") {
		t.Fatal("真实路径不该出现在指标标签里")
	}
}

// TestTracePropagation 确认 traceparent 从 HTTP 一路带到队列消息里。
//
// 这是「一次请求跨三个进程还能串起来」的关键一步：trace_id 断在队列上，
// 后面 worker 那段日志就永远接不回来。
func TestTracePropagation(t *testing.T) {
	mem := store.NewMemory()
	q := &recordingQueue{}
	srv := New(config.Config{Model: "test-model", MaxWorkers: 1}, Deps{
		Store: mem, Bus: broker.NewLocal(), Locker: coord.NewLocalLocker(), Queue: q,
	})

	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	req := httptest.NewRequest("POST", "/api/v1/tasks", strings.NewReader(`{"repo":"D:/x","problem":"p"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("traceparent", parent)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d: %s", w.Code, w.Body.String())
	}

	// 响应头回写：调用方拿它去日志里找整条链路
	back := w.Header().Get("traceparent")
	ids, ok := obs.ParseTraceParent(back)
	if !ok {
		t.Fatalf("响应里的 traceparent 不合法: %q", back)
	}
	if ids.Trace != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("应沿用上游的 trace_id，实际 %s", ids.Trace)
	}
	if ids.Span == "00f067aa0ba902b7" {
		t.Fatal("本段应该是新的 span_id")
	}

	// 队列消息带着同一个链路（trace_id 一致），worker 才能接上
	if len(q.jobs) != 1 {
		t.Fatalf("应投递 1 条消息，实际 %d", len(q.jobs))
	}
	jobIDs, ok := obs.ParseTraceParent(q.jobs[0].TraceParent)
	if !ok {
		t.Fatalf("队列消息里的 traceparent 不合法: %q", q.jobs[0].TraceParent)
	}
	if jobIDs.Trace != ids.Trace || jobIDs.Span != ids.Span {
		t.Fatalf("队列里的链路应与本次请求一致: %+v vs %+v", jobIDs, ids)
	}
}

// TestTraceWithGarbageHeader 确认客户端乱传 traceparent 不会让请求失败。
func TestTraceWithGarbageHeader(t *testing.T) {
	mem := store.NewMemory()
	q := &recordingQueue{}
	srv := New(config.Config{Model: "test-model", MaxWorkers: 1}, Deps{
		Store: mem, Bus: broker.NewLocal(), Locker: coord.NewLocalLocker(), Queue: q,
	})

	req := httptest.NewRequest("POST", "/api/v1/tasks", strings.NewReader(`{"repo":"D:/x","problem":"p"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("traceparent", "不是-traceparent")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("坏头不该让请求失败，实际 %d: %s", w.Code, w.Body.String())
	}
	if ids, ok := obs.ParseTraceParent(w.Header().Get("traceparent")); !ok || len(ids.Trace) != 32 {
		t.Fatalf("应该新开一条合法链路，实际 %q", w.Header().Get("traceparent"))
	}
}

// TestMetricsDurationMergedAcrossCodes 确认同一路由的不同状态码不会产生重复的
// summary 行。
//
// Prometheus 文本格式不允许同一指标出现相同的标签组合，抓取端遇到会整批报错
// （不是只丢一条）。耗时按 (方法, 路由) 聚合、状态码只留在计数里，才合法。
func TestMetricsDurationMergedAcrossCodes(t *testing.T) {
	srv := newAuthServer(t, "k:secret-abcdef:600:10", config.Config{})
	router := srv.Router()

	// 一次带密钥（200）、一次不带（401），命中同一个路由
	router.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest("GET", "/api/v1/tasks", nil).WithContext(context.Background()))
	req := httptest.NewRequest("GET", "/api/v1/tasks", nil)
	req.Header.Set("Authorization", "Bearer secret-abcdef")
	router.ServeHTTP(httptest.NewRecorder(), req)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()

	line := `fixpoint_http_request_duration_seconds_count{method="GET",route="/api/v1/tasks"}`
	if n := strings.Count(body, line); n != 1 {
		t.Fatalf("同一路由的 summary 应只出现一次，实际 %d 次:\n%s", n, body)
	}
	if !strings.Contains(body, line+" 2") {
		t.Fatalf("两次请求（含 401）都应计入耗时，实际:\n%s", body)
	}
	// 计数仍然按状态码分开，这才是排障时要看的
	if !strings.Contains(body, `fixpoint_http_requests_total{code="401",method="GET",route="/api/v1/tasks"} 1`) {
		t.Fatalf("401 应该单独计数:\n%s", body)
	}
}
