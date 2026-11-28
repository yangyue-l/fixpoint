package coord

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 这些用例打真实 Redis（REDIS_ADDR），验证 miniredis 覆盖不到的部分：
// 看门狗按真实时间续约。未设置 REDIS_ADDR 时自动跳过，
// 保证 `go test ./...` 在没装中间件的机器上也是绿的。
//
// 本地跑法：
//   docker run -d -p 6379:6379 redis:7-alpine
//   $env:REDIS_ADDR="127.0.0.1:6379"; go test ./internal/lock/ -run Integration -v

func integrationClients(t *testing.T) (*redis.Client, *redis.Client) {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("未设置 REDIS_ADDR，跳过真实 Redis 集成测试")
	}
	opt := &redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD"), DialTimeout: 3 * time.Second}
	a := redis.NewClient(opt)
	b := redis.NewClient(opt)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.Ping(ctx).Err(); err != nil {
		t.Skipf("Redis %s 连不上，跳过: %v", addr, err)
	}
	return a, b
}

// TestIntegrationWatchdogRenewal 是看门狗的关键证明：
// 任务跑得比 TTL 长时，锁必须一直被续约，不能被别的实例抢走。
//
// 没有看门狗的话，一次修复动辄一分钟，锁会在任务跑到一半时过期，
// 另一个实例就能同时改同一个仓库。
func TestIntegrationWatchdogRenewal(t *testing.T) {
	rdbA, rdbB := integrationClients(t)
	la := NewRedisLocker(rdbA, "itest")
	lb := NewRedisLocker(rdbB, "itest")
	ctx := context.Background()
	name := "repo:watchdog-" + time.Now().Format("150405.000")

	const ttl = 1 * time.Second
	h, err := la.Acquire(ctx, name, ttl)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	defer func() { _ = h.Release(ctx) }()

	// 睡 2.5 个 TTL：没有续约的话锁早就没了
	time.Sleep(2500 * time.Millisecond)

	if _, err := lb.Acquire(ctx, name, ttl); !errors.Is(err, ErrBusy) {
		t.Fatalf("持有超过 TTL 后锁应该仍被看门狗续着，实际: %v", err)
	}
	pttl, err := rdbA.PTTL(ctx, "itest:lock:"+name).Result()
	if err != nil {
		t.Fatalf("查 TTL 失败: %v", err)
	}
	if pttl <= 0 {
		t.Fatalf("锁已过期（PTTL=%s），看门狗没起作用", pttl)
	}
	t.Logf("续约正常，剩余 TTL=%s", pttl)
}

// TestIntegrationReleaseIsAtomic 确认释放走 Lua compare-and-delete。
func TestIntegrationReleaseIsAtomic(t *testing.T) {
	rdbA, _ := integrationClients(t)
	la := NewRedisLocker(rdbA, "itest")
	ctx := context.Background()
	name := "repo:release-" + time.Now().Format("150405.000")

	h, err := la.Acquire(ctx, name, 30*time.Second)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}
	// 把锁改成别人的（模拟过期后被抢占）
	if err := rdbA.Set(ctx, "itest:lock:"+name, "other-owner", 30*time.Second).Err(); err != nil {
		t.Fatalf("构造场景失败: %v", err)
	}
	if err := h.Release(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("应该返回 ErrLockLost，实际: %v", err)
	}
	if got := rdbA.Get(ctx, "itest:lock:"+name).Val(); got != "other-owner" {
		t.Fatalf("别人的锁被删了，当前值=%q", got)
	}
}
