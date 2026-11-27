package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedisLimiter(t *testing.T) (*Redis, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), Protocol: 2})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewRedis(rdb, "t"), mr
}

// TestRedisBurstThenDeny 覆盖 Lua 令牌桶的基本行为。
func TestRedisBurstThenDeny(t *testing.T) {
	l, _ := newTestRedisLimiter(t)
	ctx := context.Background()
	const limit = 60

	for i := 0; i < limit; i++ {
		ok, _, err := l.Allow(ctx, "api:svc-a", limit)
		if err != nil {
			t.Fatalf("第 %d 次报错: %v", i+1, err)
		}
		if !ok {
			t.Fatalf("第 %d 次就被限流了，容量应该是 %d", i+1, limit)
		}
	}

	ok, wait, err := l.Allow(ctx, "api:svc-a", limit)
	if err != nil {
		t.Fatalf("报错: %v", err)
	}
	if ok {
		t.Fatal("突发用完后应该拒绝")
	}
	if wait <= 0 || wait > 2*time.Second {
		t.Fatalf("建议等待时长不合理: %s", wait)
	}
}

// TestRedisSharedAcrossInstances 是 Redis 实现存在的唯一理由：
// 两个实例共享同一份配额。本地实现做不到这点——那样实际放行量会是配额的两倍。
func TestRedisSharedAcrossInstances(t *testing.T) {
	mr := miniredis.RunT(t)
	opt := &redis.Options{Addr: mr.Addr(), Protocol: 2}
	a := redis.NewClient(opt)
	b := redis.NewClient(opt)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	la, lb := NewRedis(a, "t"), NewRedis(b, "t")
	ctx := context.Background()
	const limit = 60

	// 两个实例各放行 30 次，共用同一个桶
	for i := 0; i < limit/2; i++ {
		if ok, _, _ := la.Allow(ctx, "task:svc-a", limit); !ok {
			t.Fatalf("实例 A 第 %d 次就被限流", i+1)
		}
		if ok, _, _ := lb.Allow(ctx, "task:svc-a", limit); !ok {
			t.Fatalf("实例 B 第 %d 次就被限流", i+1)
		}
	}

	// 第 61 次不论从哪个实例打，都必须被拒
	if ok, _, _ := la.Allow(ctx, "task:svc-a", limit); ok {
		t.Fatal("配额已被两个实例用尽，实例 A 应该拒绝")
	}
	if ok, _, _ := lb.Allow(ctx, "task:svc-a", limit); ok {
		t.Fatal("配额已被两个实例用尽，实例 B 应该拒绝")
	}
}

// TestRedisBucketExpires 确认桶会过期。
// 不过期的话，每个调用方 × 每种作用域都会在 Redis 里留一个永久 key。
func TestRedisBucketExpires(t *testing.T) {
	l, mr := newTestRedisLimiter(t)
	if ok, _, _ := l.Allow(context.Background(), "api:svc-a", 60); !ok {
		t.Fatal("第一次应该放行")
	}
	ttl := mr.TTL("t:rl:api:svc-a")
	if ttl <= 0 {
		t.Fatalf("桶没有设置过期时间（TTL=%s），会在 Redis 里永久堆积", ttl)
	}
}

// TestRedisUnlimited 确认配额 <= 0 时不碰 Redis。
func TestRedisUnlimited(t *testing.T) {
	l, mr := newTestRedisLimiter(t)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		if ok, _, _ := l.Allow(ctx, "api:x", 0); !ok {
			t.Fatalf("配额为 0 时不该限流（第 %d 次被拒）", i+1)
		}
	}
	if mr.Exists("t:rl:api:x") {
		t.Fatal("不限流时不该创建桶")
	}
}

// TestRedisMode 确认 Mode 用于启动日志与 /healthz。
func TestRedisMode(t *testing.T) {
	l, _ := newTestRedisLimiter(t)
	if got := l.Mode(); got != "redis" {
		t.Fatalf("Mode() = %q", got)
	}
}
