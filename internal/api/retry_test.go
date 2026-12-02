package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/liu/fixpoint/internal/store"
)

// TestRetryTask 覆盖续跑主路径：新建一条任务、指向链的第一次尝试、带上补充说明。
//
// 关键断言是 retry_of 指向**第一次**而不是上一次：整条链都指向同一个值，
// 按它聚合就能回答「这个 bug 一共试了几次」，工作区也按它命名，续跑才接得上。
func TestRetryTask(t *testing.T) {
	srv := newPatchServer(t)
	ctx := context.Background()

	saveTask(t, srv, &store.Task{
		ID: "t-src", RepoPath: "D:/tmp/x", Problem: "满 200 没减 30",
		Kind: store.TaskKindFix, Status: store.StatusFailed,
		Stage: "test", Error: "--- FAIL: TestFinalAtThreshold",
	})

	w := do(srv, "POST", "/api/v1/tasks/t-src/retry", `{"hint":"看看 discount.go 里的 > 200"}`, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.ID == "" {
		t.Fatalf("响应应带新任务 ID: %s", w.Body.String())
	}

	first, err := srv.store.GetTask(ctx, resp.ID)
	if err != nil {
		t.Fatalf("查新任务失败: %v", err)
	}
	if first.RetryOf != "t-src" {
		t.Fatalf("retry_of 应指向第一次尝试，实际 %q", first.RetryOf)
	}
	if first.Status != store.StatusPending {
		t.Fatalf("新任务应是 pending，实际 %s", first.Status)
	}
	if first.RepoPath != "D:/tmp/x" {
		t.Fatalf("仓库应沿用原任务，实际 %q", first.RepoPath)
	}
	if !strings.Contains(first.Problem, "满 200 没减 30") {
		t.Fatalf("原问题描述应保留: %q", first.Problem)
	}
	if !strings.Contains(first.Problem, "看看 discount.go 里的 > 200") {
		t.Fatalf("补充说明应拼进问题描述: %q", first.Problem)
	}

	// 第二次续跑：链上所有尝试都要指向同一个 root，否则工作区会被拆成两份
	first.Status = store.StatusFailed
	first.Stage = "scope"
	if err := srv.store.UpdateTask(ctx, first); err != nil {
		t.Fatalf("更新任务失败: %v", err)
	}

	if w := do(srv, "POST", "/api/v1/tasks/"+first.ID+"/retry", "", nil); w.Code != http.StatusAccepted {
		t.Fatalf("第二次续跑应 202，实际 %d: %s", w.Code, w.Body.String())
	}
	tasks, err := srv.store.ListTasks(ctx, 10)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	var second *store.Task
	for _, it := range tasks {
		if it.ID != "t-src" && it.ID != first.ID {
			second = it
		}
	}
	if second == nil {
		t.Fatal("没找到第二次续跑的任务")
	}
	if second.RetryOf != "t-src" {
		t.Fatalf("整条链都应指向第一次尝试，实际 %q", second.RetryOf)
	}
}

// TestRetryTaskRejectsWhenChainBusy 确认同一条链上还有任务在跑时不再续跑。
//
// 连点两次的代价是实打实的：两份 token 都会花掉，而它们读的是同一个工作区，
// 后一份几乎必然是在前一份没跑完的中间状态上动手。
func TestRetryTaskRejectsWhenChainBusy(t *testing.T) {
	srv := newPatchServer(t)
	ctx := context.Background()

	base := store.Task{RepoPath: "D:/tmp/x", Problem: "p", Kind: store.TaskKindFix}
	root := base
	root.ID, root.Status = "root", store.StatusFailed
	saveTask(t, srv, &root)

	busy := base
	busy.ID, busy.Status, busy.RetryOf = "busy", store.StatusRunning, "root"
	saveTask(t, srv, &busy)

	w := do(srv, "POST", "/api/v1/tasks/root/retry", "", nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("链上有任务在跑时应 409，实际 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"active":1`) {
		t.Fatalf("响应应说明在跑几个: %s", w.Body.String())
	}

	// 等它跑完（这里是直接改状态）就能续跑了
	b, err := srv.store.GetTask(ctx, "busy")
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	b.Status = store.StatusFailed
	if err := srv.store.UpdateTask(ctx, b); err != nil {
		t.Fatalf("更新任务失败: %v", err)
	}

	if w := do(srv, "POST", "/api/v1/tasks/root/retry", "", nil); w.Code != http.StatusAccepted {
		t.Fatalf("链空闲时应 202，实际 %d: %s", w.Code, w.Body.String())
	}
}

// TestRetryTaskConcurrent 确认并发点多次只会建一条任务。
//
// 「查 + 建」如果不在同一把锁里，N 个请求会同时读到「没有在跑的」，
// 于是全部通过——单线程的用例永远测不出这个，必须真并发。
func TestRetryTaskConcurrent(t *testing.T) {
	srv := newPatchServer(t)
	saveTask(t, srv, &store.Task{
		ID: "root", RepoPath: "D:/tmp/x", Problem: "p",
		Kind: store.TaskKindFix, Status: store.StatusFailed,
	})

	router := srv.Router()
	const reqs = 8
	codes := make([]int, reqs)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < reqs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 尽量让所有请求挤在同一瞬间
			r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/root/retry", nil)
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
		t.Fatalf("并发续跑 %d 次应只建 1 条任务，实际 %d（codes=%v）", reqs, accepted, codes)
	}
}

// TestRetryTaskGuards 覆盖不该开门的情况：已成功、还在跑、取消、验证任务、不存在。
func TestRetryTaskGuards(t *testing.T) {
	srv := newPatchServer(t)

	base := store.Task{RepoPath: "D:/tmp/x", Problem: "p", Kind: store.TaskKindFix}
	mk := func(id string, status store.Status, kind string) *store.Task {
		tk := base
		tk.ID, tk.Status, tk.Kind = id, status, kind
		return &tk
	}
	saveTask(t, srv, mk("t-ok", store.StatusSucceeded, store.TaskKindFix))
	saveTask(t, srv, mk("t-run", store.StatusRunning, store.TaskKindFix))
	saveTask(t, srv, mk("t-cancel", store.StatusCanceled, store.TaskKindFix))
	saveTask(t, srv, mk("t-verify", store.StatusFailed, store.TaskKindVerify))

	for id, want := range map[string]int{
		"t-ok":     http.StatusConflict,
		"t-run":    http.StatusConflict,
		"t-cancel": http.StatusConflict,
		"t-verify": http.StatusConflict,
		"t-nope":   http.StatusNotFound,
	} {
		if w := do(srv, "POST", "/api/v1/tasks/"+id+"/retry", "", nil); w.Code != want {
			t.Fatalf("%s 应返回 %d，实际 %d: %s", id, want, w.Code, w.Body.String())
		}
	}

	// 补充说明写了但不是合法 JSON：必须报错，不能静默丢掉
	saveTask(t, srv, mk("t-bad", store.StatusFailed, store.TaskKindFix))
	if w := do(srv, "POST", "/api/v1/tasks/t-bad/retry", `{hint:`, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，实际 %d", w.Code)
	}
}
