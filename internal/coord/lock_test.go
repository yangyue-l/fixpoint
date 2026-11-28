package coord

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestLockers 在同一个内存 Redis 上建两个 Locker，模拟两个服务实例。
func newTestLockers(t *testing.T) (*RedisLocker, *RedisLocker, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	opt := &redis.Options{Addr: mr.Addr(), Protocol: 2}
	a := redis.NewClient(opt)
	b := redis.NewClient(opt)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return NewRedisLocker(a, "t"), NewRedisLocker(b, "t"), mr
}

// TestRedisLockExclusive 是核心断言：同一把锁同时只能有一个持有者。
func TestRedisLockExclusive(t *testing.T) {
	la, lb, _ := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:abc", 30*time.Second)
	if err != nil {
		t.Fatalf("第一个实例加锁失败: %v", err)
	}
	defer func() { _ = h.Release(ctx) }()

	if _, err := lb.Acquire(ctx, "repo:abc", 30*time.Second); !errors.Is(err, ErrBusy) {
		t.Fatalf("第二个实例应该拿到 ErrBusy，实际: %v", err)
	}
}

// TestRedisLockSetsTTL 确认锁一定带过期时间。
// 不带 TTL 的锁 = 进程被 kill 后永久死锁，这是最不能犯的错。
func TestRedisLockSetsTTL(t *testing.T) {
	la, _, mr := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:ttl", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	defer func() { _ = h.Release(ctx) }()

	ttl := mr.TTL("t:lock:repo:ttl")
	if ttl <= 0 {
		t.Fatalf("锁没有设置过期时间（TTL=%s），进程崩溃就会死锁", ttl)
	}
	if ttl > 30*time.Second {
		t.Fatalf("TTL=%s 超过了申请的 30s", ttl)
	}
}

// TestRedisLockReleaseAllowsReacquire 确认释放后别人能拿到。
func TestRedisLockReleaseAllowsReacquire(t *testing.T) {
	la, lb, _ := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:rel", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	if err := h.Release(ctx); err != nil {
		t.Fatalf("释放失败: %v", err)
	}
	if _, err := lb.Acquire(ctx, "repo:rel", 30*time.Second); err != nil {
		t.Fatalf("释放后另一个实例应该能拿到锁，实际: %v", err)
	}
}

// TestRedisLockReleaseRejectsForeignOwner 覆盖经典事故：
// A 的锁过期后被 B 拿走，A 再来释放时不能删掉 B 的锁。
func TestRedisLockReleaseRejectsForeignOwner(t *testing.T) {
	la, _, mr := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:stolen", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}

	// 模拟「锁过期后被别人抢走」
	if err := mr.Set("t:lock:repo:stolen", "someone-else-token"); err != nil {
		t.Fatalf("构造抢占场景失败: %v", err)
	}

	err = h.Release(ctx)
	if !errors.Is(err, ErrLockLost) {
		t.Fatalf("释放非自己持有的锁应该返回 ErrLockLost，实际: %v", err)
	}
	if got, _ := mr.Get("t:lock:repo:stolen"); got != "someone-else-token" {
		t.Fatalf("别人的锁被删掉了，当前值=%q", got)
	}
}

// TestRedisLockAcquireWait 确认排队：锁释放后等待者能接上。
func TestRedisLockAcquireWait(t *testing.T) {
	la, lb, _ := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:wait", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}

	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = h.Release(ctx)
	}()

	h2, err := lb.AcquireWait(ctx, "repo:wait", 30*time.Second, 3*time.Second)
	if err != nil {
		t.Fatalf("排队等待应该成功，实际: %v", err)
	}
	_ = h2.Release(ctx)
}

// TestRedisLockAcquireWaitTimeout 确认等不到就明确失败，而不是无限等。
func TestRedisLockAcquireWaitTimeout(t *testing.T) {
	la, lb, _ := newTestLockers(t)
	ctx := context.Background()

	h, err := la.Acquire(ctx, "repo:timeout", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	defer func() { _ = h.Release(ctx) }()

	start := time.Now()
	_, err = lb.AcquireWait(ctx, "repo:timeout", 30*time.Second, 300*time.Millisecond)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("应该超时返回 ErrBusy，实际: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("没等够就返回了（%s）", elapsed)
	}
}

// TestRedisLockAcquireWaitCanceled 确认 ctx 取消能中断排队，否则任务取消不了。
func TestRedisLockAcquireWaitCanceled(t *testing.T) {
	la, lb, _ := newTestLockers(t)
	h, err := la.Acquire(context.Background(), "repo:cancel", 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	defer func() { _ = h.Release(context.Background()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := lb.AcquireWait(ctx, "repo:cancel", 30*time.Second, 10*time.Second); err == nil {
		t.Fatal("ctx 取消后应该返回错误")
	}
}

// TestRepoName 确认锁名规约：同一仓库的不同写法必须映射到同一把锁，
// 否则 D:\a\b 与 D:/a/b 会各开一把锁，互斥形同虚设。
func TestRepoName(t *testing.T) {
	dir := t.TempDir()

	n1, err := RepoName(dir)
	if err != nil {
		t.Fatalf("RepoName 失败: %v", err)
	}
	if !strings.HasPrefix(n1, "repo:") {
		t.Fatalf("锁名应该带 repo: 前缀，实际 %q", n1)
	}

	// 带 .. 和 . 的等价写法必须规约到同一个名字
	n2, err := RepoName(filepath.Join(dir, "sub", "..", "."))
	if err != nil {
		t.Fatalf("RepoName 失败: %v", err)
	}
	if n1 != n2 {
		t.Fatalf("同一仓库的不同写法算出了不同锁名: %q vs %q", n1, n2)
	}

	n3, _ := RepoName(filepath.Join(dir, "another"))
	if n1 == n3 {
		t.Fatal("不同仓库算出了相同锁名，互斥会误伤")
	}
}

// TestLocalLock 确认降级实现的互斥与排队行为。
func TestLocalLock(t *testing.T) {
	l := NewLocalLocker()
	ctx := context.Background()

	h, err := l.Acquire(ctx, "repo:x", time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	if _, err := l.Acquire(ctx, "repo:x", time.Second); !errors.Is(err, ErrBusy) {
		t.Fatalf("应该 ErrBusy，实际: %v", err)
	}

	select {
	case <-h.Lost():
		t.Fatal("进程内锁不应该报告丢失")
	default:
	}

	if err := h.Release(ctx); err != nil {
		t.Fatalf("释放失败: %v", err)
	}
	h2, err := l.AcquireWait(ctx, "repo:x", time.Second, time.Second)
	if err != nil {
		t.Fatalf("释放后应该能拿到: %v", err)
	}
	_ = h2.Release(ctx)
}
