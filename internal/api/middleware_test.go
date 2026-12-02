package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/liu/fixpoint/internal/auth"
	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/ratelimit"
	"github.com/liu/fixpoint/internal/store"
)

// newAuthServer 造一个启用了鉴权与限流的服务。
func newAuthServer(t *testing.T, rawKeys string, cfg config.Config) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	keys, err := auth.ParseKeys(rawKeys)
	if err != nil {
		t.Fatalf("解析 API_KEYS 失败: %v", err)
	}
	if cfg.Model == "" {
		cfg.Model = "test-model"
	}
	return New(cfg, Deps{
		Store:   store.NewMemory(),
		Bus:     broker.NewLocal(),
		Locker:  coord.NewLocalLocker(),
		Queue:   &recordingQueue{},
		Keys:    auth.New(keys),
		Limiter: ratelimit.NewLocal(),
	})
}

func do(srv *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, r)
	return w
}

// TestKeyRotationSharesQuota 确认轮换过渡期新旧两把密钥共用同一份额度。
//
// 如果限流桶按密钥摘要分桶，换 key 就等于把配额清零——轮换期间正好能刷一波，
// 而那恰恰是最需要限流生效的时候。所以桶名用调用方名字。
func TestKeyRotationSharesQuota(t *testing.T) {
	srv := newAuthServer(t, "demo:new-secret:2:2,demo:old-secret:2:2", config.Config{})

	hit := func(secret string) int {
		return do(srv, "GET", "/api/v1/tasks", "", map[string]string{
			"Authorization": "Bearer " + secret,
		}).Code
	}

	if code := hit("new-secret"); code != http.StatusOK {
		t.Fatalf("新密钥应通过，实际 %d", code)
	}
	if code := hit("old-secret"); code != http.StatusOK {
		t.Fatalf("过渡期旧密钥也应通过，实际 %d", code)
	}
	// 两把密钥已经合计用掉 2 个令牌，第 3 次必须被拦
	if code := hit("new-secret"); code != http.StatusTooManyRequests {
		t.Fatalf("两把密钥应共用配额（第 3 次 429），实际 %d", code)
	}
}

// TestUnauthorizedWithoutKey 确认没带密钥就是 401，且给出标准挑战头。
func TestUnauthorizedWithoutKey(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 100, TaskRateLimitRPM: 10})

	w := do(srv, "GET", "/api/v1/tasks", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，实际 %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Bearer") {
		t.Fatalf("401 应该带 Bearer 挑战头，实际 %q", got)
	}
}

// TestUnauthorizedWithWrongKey 确认错误密钥也是 401，且不区分「不存在」与「不匹配」。
func TestUnauthorizedWithWrongKey(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 100, TaskRateLimitRPM: 10})

	for _, h := range []map[string]string{
		{"Authorization": "Bearer wrong-secret"},
		{"Authorization": "secret-a"}, // 少了 Bearer 前缀
		{"X-API-Key": "wrong-secret"},
	} {
		if w := do(srv, "GET", "/api/v1/tasks", "", h); w.Code != http.StatusUnauthorized {
			t.Fatalf("头部 %v 期望 401，实际 %d", h, w.Code)
		}
	}
}

// TestAuthorizedWithBothHeaderStyles 确认两种常见写法都认。
func TestAuthorizedWithBothHeaderStyles(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 100, TaskRateLimitRPM: 10})

	for _, h := range []map[string]string{
		{"Authorization": "Bearer secret-a"},
		{"X-API-Key": "secret-a"},
	} {
		w := do(srv, "GET", "/api/v1/tasks", "", h)
		if w.Code != http.StatusOK {
			t.Fatalf("头部 %v 期望 200，实际 %d: %s", h, w.Code, w.Body.String())
		}
	}
}

// TestHealthzNeedsNoKey 确认探针接口不需要密钥——
// 探针拿不到密钥，要鉴权就等于把整个服务探成下线。
func TestHealthzNeedsNoKey(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 100, TaskRateLimitRPM: 10})

	w := do(srv, "GET", "/healthz", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 healthz 失败: %v", err)
	}
	if body["auth"] != true {
		t.Fatalf("healthz 应该报告鉴权已启用，实际 %v", body["auth"])
	}
}

// TestAuthDisabledWhenNoKeys 确认未配置密钥时放行，但 healthz 如实报告未启用。
func TestAuthDisabledWhenNoKeys(t *testing.T) {
	srv := newAuthServer(t, "", config.Config{RateLimitRPM: 100, TaskRateLimitRPM: 10})

	if w := do(srv, "GET", "/api/v1/tasks", "", nil); w.Code != http.StatusOK {
		t.Fatalf("未启用鉴权时应放行，实际 %d", w.Code)
	}

	w := do(srv, "GET", "/healthz", "", nil)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["auth"] != false {
		t.Fatalf("healthz 应该报告鉴权未启用，实际 %v", body["auth"])
	}
}

// TestTaskSubmissionRateLimited 确认提交任务用单独的、更紧的桶。
func TestTaskSubmissionRateLimited(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 1000, TaskRateLimitRPM: 1})
	h := map[string]string{"Authorization": "Bearer secret-a"}
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	if w := do(srv, "POST", "/api/v1/tasks", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("第一次提交应 202，实际 %d: %s", w.Code, w.Body.String())
	}

	w := do(srv, "POST", "/api/v1/tasks", body, h)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("第二次提交应 429，实际 %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 应该带 Retry-After 头")
	}
}

// TestReadBucketNotDrainedByTaskLimit 确认两个桶互不连坐：
// 提交额度用光后，查任务列表照常可用（前端还要轮询进度）。
func TestReadBucketNotDrainedByTaskLimit(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 1000, TaskRateLimitRPM: 1})
	h := map[string]string{"Authorization": "Bearer secret-a"}
	body := `{"repo":"D:/tmp/x","problem":"边界错"}`

	_ = do(srv, "POST", "/api/v1/tasks", body, h) // 用掉唯一的提交额度
	if w := do(srv, "POST", "/api/v1/tasks", body, h); w.Code != http.StatusTooManyRequests {
		t.Fatalf("提交应该已被限流，实际 %d", w.Code)
	}
	if w := do(srv, "GET", "/api/v1/tasks", "", h); w.Code != http.StatusOK {
		t.Fatalf("读接口不该被提交限流连坐，实际 %d", w.Code)
	}
}

// TestRateLimitPerKey 确认配额按调用方隔离，一个客户端打满不影响别人。
func TestRateLimitPerKey(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a,svc-b:secret-b", config.Config{RateLimitRPM: 2, TaskRateLimitRPM: 1})
	a := map[string]string{"Authorization": "Bearer secret-a"}
	b := map[string]string{"Authorization": "Bearer secret-b"}

	for i := 0; i < 2; i++ {
		if w := do(srv, "GET", "/api/v1/tasks", "", a); w.Code != http.StatusOK {
			t.Fatalf("svc-a 第 %d 次应 200，实际 %d", i+1, w.Code)
		}
	}
	if w := do(srv, "GET", "/api/v1/tasks", "", a); w.Code != http.StatusTooManyRequests {
		t.Fatalf("svc-a 应该被限流，实际 %d", w.Code)
	}
	if w := do(srv, "GET", "/api/v1/tasks", "", b); w.Code != http.StatusOK {
		t.Fatalf("svc-b 不该被 svc-a 连坐，实际 %d", w.Code)
	}
}

// TestUnauthenticatedDoesNotConsumeQuota 确认鉴权排在限流之前：
// 不带密钥的请求不能消耗合法调用方的配额。
func TestUnauthenticatedDoesNotConsumeQuota(t *testing.T) {
	srv := newAuthServer(t, "svc-a:secret-a", config.Config{RateLimitRPM: 1, TaskRateLimitRPM: 10})
	h := map[string]string{"Authorization": "Bearer secret-a"}

	// 先用无效密钥打 20 次，如果限流在鉴权之前，svc-a 的桶就被打空了
	for i := 0; i < 20; i++ {
		_ = do(srv, "GET", "/api/v1/tasks", "", map[string]string{"Authorization": "Bearer bad"})
	}
	if w := do(srv, "GET", "/api/v1/tasks", "", h); w.Code != http.StatusOK {
		t.Fatalf("合法调用方的配额被未认证请求消耗了，实际 %d", w.Code)
	}
}
