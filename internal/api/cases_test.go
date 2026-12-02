package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/store"
	"time"
)

// fakeCaseStore 记录下架请求，用来断言 API 到底删了什么。
type fakeCaseStore struct {
	deleted []string
	count   int64
	err     error
}

func (f *fakeCaseStore) Add(context.Context, cases.Case) error { return nil }
func (f *fakeCaseStore) Recall(context.Context, string, int) ([]cases.Case, error) {
	return nil, nil
}
func (f *fakeCaseStore) Delete(_ context.Context, id string) (int64, error) {
	f.deleted = append(f.deleted, id)
	return f.count, f.err
}
func (f *fakeCaseStore) DeleteBefore(context.Context, time.Time) (int64, error) { return 0, nil }
func (f *fakeCaseStore) Trim(context.Context, int) (int64, error)               { return 0, nil }
func (f *fakeCaseStore) Mode() string                                           { return "fake" }
func (f *fakeCaseStore) Close() error                                           { return nil }

func newCaseServer(t *testing.T, cs cases.Store, mode string) *Server {
	t.Helper()
	return New(config.Config{Model: "test-model", MaxWorkers: 1}, Deps{
		Store:    store.NewMemory(),
		Bus:      broker.NewLocal(),
		Locker:   coord.NewLocalLocker(),
		Queue:    queue.NewLocal(1, 0),
		Cases:    cs,
		CaseMode: mode,
	})
}

// TestDeleteCase 覆盖正常下架：必须把 ID 透传给案例库。
func TestDeleteCase(t *testing.T) {
	cs := &fakeCaseStore{count: 1}
	srv := newCaseServer(t, cs, "milvus")

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1/cases/task-123", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", w.Code, w.Body.String())
	}
	if len(cs.deleted) != 1 || cs.deleted[0] != "task-123" {
		t.Fatalf("下架的 ID 不对: %v", cs.deleted)
	}
}

// TestDeleteCaseNotFound 确认删不存在的案例回 404。
// 假装成功会让人以为已经撤掉了，而那条错误教材还在继续被召回。
func TestDeleteCaseNotFound(t *testing.T) {
	srv := newCaseServer(t, &fakeCaseStore{count: 0}, "milvus")

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1/cases/nope", nil))

	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d: %s", w.Code, w.Body.String())
	}
}

// TestDeleteCaseDisabled 确认案例库没启用时明确拒绝，而不是回 200 假装删了。
func TestDeleteCaseDisabled(t *testing.T) {
	cs := &fakeCaseStore{count: 0}
	srv := newCaseServer(t, cs, "off")

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1/cases/anything", nil))

	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，实际 %d: %s", w.Code, w.Body.String())
	}
	if len(cs.deleted) != 0 {
		t.Fatal("案例库未启用时不该调用删除")
	}
}
