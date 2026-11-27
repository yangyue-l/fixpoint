package ratelimit

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 打真实 Redis 的集成测试：验证 Lua 脚本在真 Redis 上也能跑
// （miniredis 的 Lua 是 gopher-lua 实现，和 Redis 自带的有细微差别）。
//
//   $env:REDIS_ADDR="127.0.0.1:6379"; go test ./internal/ratelimit/ -run Integration -v

func integrationLimiters(t *testing.T) (*Redis, *Redis, *redis.Client) {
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
	// 用独立前缀，避免和开发环境的桶互相污染
	return NewRedis(a, "itest"), NewRedis(b, "itest"), a
}

// TestIntegrationSharedQuota 在真 Redis 上确认两个实例共用同一份配额。
func TestIntegrationSharedQuota(t *testing.T) {
	la, lb, rdb := integrationLimiters(t)
	ctx := context.Background()
	key := "task:itest-" + t.Name()
	const limit = 20

	// 每次跑之前清掉可能残留的桶
	_ = rdb.Del(ctx, "itest:rl:"+key).Err()

	for i := 0; i < limit/2; i++ {
		if ok, _, err := la.Allow(ctx, key, limit); err != nil || !ok {
			t.Fatalf("实例 A 第 %d 次被拒: ok=%v err=%v", i+1, ok, err)
		}
		if ok, _, err := lb.Allow(ctx, key, limit); err != nil || !ok {
			t.Fatalf("实例 B 第 %d 次被拒: ok=%v err=%v", i+1, ok, err)
		}
	}

	okA, waitA, err := la.Allow(ctx, key, limit)
	if err != nil {
		t.Fatalf("报错: %v", err)
	}
	if okA {
		t.Fatal("配额已被两个实例用尽，实例 A 应该拒绝")
	}
	if waitA <= 0 {
		t.Fatalf("应该给出建议等待时长，实际 %s", waitA)
	}
	if okB, _, _ := lb.Allow(ctx, key, limit); okB {
		t.Fatal("配额已被两个实例用尽，实例 B 应该拒绝")
	}

	ttl, err := rdb.TTL(ctx, "itest:rl:"+key).Result()
	if err != nil {
		t.Fatalf("查 TTL 失败: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("桶没有过期时间（TTL=%s）", ttl)
	}
	t.Logf("共享配额生效，拒绝时建议等待 %s，桶剩余 TTL %s", waitA, ttl)
}
