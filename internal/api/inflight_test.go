package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/store"
)

// TestInflightCapPerCaller 覆盖「按调用方的并发任务上限」。
//
// 它和限流是两回事：限流管入口速度（每秒能提几次），
// 这里管同时在跑的量（队列里堆了多少没跑完的）。
func TestInflightCapPerCaller(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{
		RateLimitRPM: 1000, TaskRateLimitRPM: 100, MaxInflightPerCaller: 1,
	})
	h := map[string]string{"Authorization": "Bearer secret-a"}
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	if w := do(srv, "POST", "/api/v1/tasks", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("第一次提交应 202，实际 %d: %s", w.Code, w.Body.String())
	}

	w := do(srv, "POST", "/api/v1/tasks", body, h)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超出并发上限应 429，实际 %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Inflight int `json:"inflight"`
		Max      int `json:"max"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Inflight != 1 || resp.Max != 1 {
		t.Fatalf("响应应说明 inflight=1 max=1，实际 %+v", resp)
	}

	// 任务跑完后配额应自动释放（状态一变，计数就降下来）
	ctx := context.Background()
	tasks, err := srv.store.ListTasks(ctx, 10)
	if err != nil || len(tasks) == 0 {
		t.Fatalf("查任务失败: %v", err)
	}
	tasks[0].Status = store.StatusSucceeded
	if err := srv.store.UpdateTask(ctx, tasks[0]); err != nil {
		t.Fatalf("更新任务失败: %v", err)
	}

	if w := do(srv, "POST", "/api/v1/tasks", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("任务结束后应能再次提交，实际 %d: %s", w.Code, w.Body.String())
	}
}

// TestInflightCapIsolation 确认配额按调用方隔离。
func TestInflightCapIsolation(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a,svc-b:secret-b", config.Config{
		RateLimitRPM: 1000, TaskRateLimitRPM: 100, MaxInflightPerCaller: 1,
	})
	a := map[string]string{"Authorization": "Bearer secret-a"}
	b := map[string]string{"Authorization": "Bearer secret-b"}
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	if w := do(srv, "POST", "/api/v1/tasks", body, a); w.Code != http.StatusAccepted {
		t.Fatalf("svc-a 首次应 202，实际 %d", w.Code)
	}
	if w := do(srv, "POST", "/api/v1/tasks", body, a); w.Code != http.StatusTooManyRequests {
		t.Fatalf("svc-a 应被限，实际 %d", w.Code)
	}
	if w := do(srv, "POST", "/api/v1/tasks", body, b); w.Code != http.StatusAccepted {
		t.Fatalf("svc-b 不该被 svc-a 连坐，实际 %d", w.Code)
	}
}

// TestInflightCapUnderConcurrency 确认并发提交时配额不会被击穿。
//
// 单线程的用例永远测不出这里的问题：配额检查如果只把「查计数」包进锁、
// 让「落库」留在锁外，N 个并发请求会同时读到 0，于是全部通过。
// 必须真并发打开这个窗口，才能证明锁确实覆盖到了落库那一步。
func TestInflightCapUnderConcurrency(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{
		RateLimitRPM: 10000, TaskRateLimitRPM: 10000, MaxInflightPerCaller: 1,
	})
	// 复用同一个 Router：每次调用都新建会绕开 gin 里共享的东西，
	// 虽然本用例只依赖锁，但保持和真实服务一致的调用形态更可信。
	router := srv.Router()
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	const reqs = 8
	codes := make([]int, reqs)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < reqs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 尽量让所有请求挤在同一瞬间
			r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer secret-a")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			codes[i] = w.Code
		}(i)
	}
	close(start)
	wg.Wait()

	accepted := 0
	for _, c := range codes {
		if c == http.StatusAccepted {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("上限为 1 时 %d 个并发请求应只接受 1 个，实际 %d（codes=%v）", reqs, accepted, codes)
	}
}

// TestInflightCapDisabled 确认上限为 0 时不做限制。
func TestInflightCapDisabled(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{
		RateLimitRPM: 1000, TaskRateLimitRPM: 1000, MaxInflightPerCaller: 0,
	})
	h := map[string]string{"Authorization": "Bearer secret-a"}
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	for i := 0; i < 5; i++ {
		if w := do(srv, "POST", "/api/v1/tasks", body, h); w.Code != http.StatusAccepted {
			t.Fatalf("第 %d 次提交应 202，实际 %d", i+1, w.Code)
		}
	}
}

// TestInflightCapWithoutAuth 确认未启用鉴权时不计数（没有调用方身份可依附）。
func TestInflightCapWithoutAuth(t *testing.T) {
	srv := newAuthServer(t, "", config.Config{
		RateLimitRPM: 1000, TaskRateLimitRPM: 1000, MaxInflightPerCaller: 1,
	})
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	for i := 0; i < 3; i++ {
		if w := do(srv, "POST", "/api/v1/tasks", body, nil); w.Code != http.StatusAccepted {
			t.Fatalf("未启用鉴权时第 %d 次应 202，实际 %d", i+1, w.Code)
		}
	}
}
