package coord

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 打真实 Redis（REDIS_ADDR），验证跨实例语义：A 实例发取消、B 实例收到。
// 未设置 REDIS_ADDR 时自动跳过。
//
// 本地跑法：
//   $env:REDIS_ADDR="127.0.0.1:6379"; go test ./internal/cancel/ -run Integration -v

func integrationPair(t *testing.T) (*redis.Client, *redis.Client) {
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

// TestIntegrationCrossInstanceCancel 是两个实例之间的完整往返：
// A 发取消，B 上正在跑的任务应当立刻看到。
func TestIntegrationCrossInstanceCancel(t *testing.T) {
	ra, rb := integrationPair(t)
	prefix := "fixpoint-test-" + time.Now().Format("150405.000000")

	api := NewRedisSignal(ra, SignalRedisOptions{Prefix: prefix})    // 收请求的那个实例
	worker := NewRedisSignal(rb, SignalRedisOptions{Prefix: prefix}) // 跑任务的那个实例
	defer func() { _ = api.Close() }()
	defer func() { _ = worker.Close() }()

	taskID := "task-cross-instance"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ch, stop := worker.Watch(ctx, taskID)
	defer stop()

	// 给 SUBSCRIBE 一点时间生效，否则测的是「订阅还没登记」的竞态，
	// 而不是取消本身。真实场景里 SSE/任务启动和用户点击之间隔着人的反应时间。
	time.Sleep(200 * time.Millisecond)

	if err := api.Request(ctx, taskID); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("另一个实例发出的取消没有送达")
	}
}

// TestIntegrationCancelBeforeWatch 覆盖排队窗口：
// 取消发出时任务还没被取走，信号靠 Redis key 留存，Watch 时立刻可见。
func TestIntegrationCancelBeforeWatch(t *testing.T) {
	ra, rb := integrationPair(t)
	prefix := "fixpoint-test-" + time.Now().Format("150405.000000")

	api := NewRedisSignal(ra, SignalRedisOptions{Prefix: prefix})
	worker := NewRedisSignal(rb, SignalRedisOptions{Prefix: prefix})

	taskID := "task-pending"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := api.Request(ctx, taskID); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	ch, stop := worker.Watch(ctx, taskID)
	defer stop()

	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("取消标记没有留存，排队中的任务会照跑")
	}

	// 收尾：删掉标记，避免同一秒内重复跑测试时互相干扰
	_ = ra.Del(ctx, prefix+":cancel:"+taskID).Err()
}
