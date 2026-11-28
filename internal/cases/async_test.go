package cases

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeStore 是可控的案例库桩：能阻塞写入、能记下所有动作。
type fakeStore struct {
	mu      sync.Mutex
	added   []Case
	block   chan struct{}
	started chan struct{}
	once    sync.Once
	fail    error
	closed  bool

	recall     []Case
	deleted    []string
	deleteFrom []time.Time
	trimMax    []int
}

func (f *fakeStore) Add(ctx context.Context, c Case) error {
	f.once.Do(func() {
		if f.started != nil {
			close(f.started)
		}
	})
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.added = append(f.added, c)
	return nil
}

func (f *fakeStore) Recall(context.Context, string, int) ([]Case, error) {
	return f.recall, nil
}

func (f *fakeStore) Delete(_ context.Context, id string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return 1, nil
}

func (f *fakeStore) DeleteBefore(_ context.Context, cutoff time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteFrom = append(f.deleteFrom, cutoff)
	return 1, nil
}

func (f *fakeStore) Trim(_ context.Context, max int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trimMax = append(f.trimMax, max)
	return 1, nil
}

func (f *fakeStore) Mode() string { return "fake" }

func (f *fakeStore) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeStore) written() []Case {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Case(nil), f.added...)
}

// TestAsyncAddDoesNotBlock 是这次改动的核心断言：
// 写案例要先算向量再插库，这段耗时不能挂在任务收尾上。
func TestAsyncAddDoesNotBlock(t *testing.T) {
	inner := &fakeStore{block: make(chan struct{})}
	a := NewAsync(inner, AsyncOptions{QueueSize: 4, Workers: 1})

	start := time.Now()
	if err := a.Add(context.Background(), Case{ID: "c1", Problem: "边界错"}); err != nil {
		t.Fatalf("入队失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Add 应该立刻返回，实际耗时 %s", elapsed)
	}

	// 放行并关闭：关闭会等 worker 把队列排空
	close(inner.block)
	if err := a.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	got := inner.written()
	if len(got) != 1 || got[0].ID != "c1" {
		t.Fatalf("案例最终应该写进去，实际 %+v", got)
	}
	if !inner.closed {
		t.Fatal("Close 应该把底层实现也关掉")
	}
}

// TestAsyncDropsWhenFull 确认队列满时丢新的、不阻塞，并且会计数。
// 阻塞的代价是「修复任务卡在收尾」，那比少存一条案例严重得多。
func TestAsyncDropsWhenFull(t *testing.T) {
	inner := &fakeStore{block: make(chan struct{}), started: make(chan struct{})}
	a := NewAsync(inner, AsyncOptions{QueueSize: 1, Workers: 1})

	if err := a.Add(context.Background(), Case{ID: "in-flight"}); err != nil {
		t.Fatalf("第一次入队失败: %v", err)
	}
	// 等 worker 真正开始写第一条，此时队列（容量 1）是空的
	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 没有开始写入")
	}

	if err := a.Add(context.Background(), Case{ID: "buffered"}); err != nil {
		t.Fatalf("第二次入队失败: %v", err)
	}
	// 队列已满，第三条必须被丢弃且不报错（写案例失败不是调用方的错）
	if err := a.Add(context.Background(), Case{ID: "dropped"}); err != nil {
		t.Fatalf("队列满时不该返回错误: %v", err)
	}
	if got := a.Dropped(); got != 1 {
		t.Fatalf("应该记录 1 条丢弃，实际 %d", got)
	}

	close(inner.block)
	if err := a.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if n := len(inner.written()); n != 2 {
		t.Fatalf("应该写进去 2 条（在写的 + 排队的），实际 %d", n)
	}
}

// TestAsyncCloseDrains 确认正常退出时队列里剩下的会被写完。
// 不排空的话，每次滚动发布都会丢最后几条——而那恰恰是最新的修复。
func TestAsyncCloseDrains(t *testing.T) {
	inner := &fakeStore{}
	a := NewAsync(inner, AsyncOptions{QueueSize: 8, Workers: 1})

	for _, id := range []string{"c1", "c2", "c3"} {
		if err := a.Add(context.Background(), Case{ID: id}); err != nil {
			t.Fatalf("入队 %s 失败: %v", id, err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	got := inner.written()
	if len(got) != 3 {
		t.Fatalf("关闭前应该把 3 条都写完，实际 %d 条", len(got))
	}
	// 重复关闭不是错误（app.Close 与显式关闭可能撞车）
	if err := a.Close(); err != nil {
		t.Fatalf("重复关闭不该报错: %v", err)
	}
}

// TestAsyncAddAfterClose 确认关闭之后再写会明确报错，而不是静默丢弃。
func TestAsyncAddAfterClose(t *testing.T) {
	a := NewAsync(&fakeStore{}, AsyncOptions{})
	if err := a.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if err := a.Add(context.Background(), Case{ID: "x"}); err == nil {
		t.Fatal("关闭后写入应该报错")
	}
}

// TestAsyncWriteFailureDoesNotPanic 确认写入失败只记日志，不会把进程带崩。
func TestAsyncWriteFailureDoesNotPanic(t *testing.T) {
	inner := &fakeStore{fail: errors.New("milvus down")}
	a := NewAsync(inner, AsyncOptions{})

	if err := a.Add(context.Background(), Case{ID: "c1"}); err != nil {
		t.Fatalf("入队失败: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if n := len(inner.written()); n != 0 {
		t.Fatalf("写入失败时不该有记录，实际 %d 条", n)
	}
}

// TestAsyncDelegates 确认只有 Add 被异步化，其余操作仍然同步。
// Recall 如果也排队，任务开工前就拿不到提示了。
func TestAsyncDelegates(t *testing.T) {
	inner := &fakeStore{recall: []Case{{ID: "hit", Score: 0.9}}}
	a := NewAsync(inner, AsyncOptions{})
	defer func() { _ = a.Close() }()

	if a.Mode() != "fake+async" {
		t.Fatalf("Mode 应带上 +async，实际 %q", a.Mode())
	}

	got, err := a.Recall(context.Background(), "问题", 3)
	if err != nil || len(got) != 1 || got[0].ID != "hit" {
		t.Fatalf("召回应该直接透传，实际 %+v err=%v", got, err)
	}

	if n, err := a.Delete(context.Background(), "c9"); err != nil || n != 1 {
		t.Fatalf("下架应该直接透传，实际 n=%d err=%v", n, err)
	}
	if _, err := a.DeleteBefore(context.Background(), time.Now()); err != nil {
		t.Fatalf("清理应该直接透传: %v", err)
	}
	// Trim 也必须是同步的：调用方要拿返回值写「这轮删了几条」的日志，
	// 异步化之后那个数字就没意义了。
	if n, err := a.Trim(context.Background(), 100); err != nil || n != 1 {
		t.Fatalf("条数清理应该直接透传，实际 n=%d err=%v", n, err)
	}
	if len(inner.deleted) != 1 || inner.deleted[0] != "c9" {
		t.Fatalf("下架的 ID 没传到内层: %v", inner.deleted)
	}
	if len(inner.deleteFrom) != 1 {
		t.Fatalf("清理没传到内层: %v", inner.deleteFrom)
	}
	if len(inner.trimMax) != 1 || inner.trimMax[0] != 100 {
		t.Fatalf("条数上限没传到内层: %v", inner.trimMax)
	}
}
