package broker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liu/fixpoint/internal/agent"
)

// 打真实 Redis 的集成测试。未设置 REDIS_ADDR 时自动跳过，
// 保证 `go test ./...` 在没装中间件的机器上也是绿的。
//
//   $env:REDIS_ADDR="127.0.0.1:6379"; go test ./internal/broker/ -run Integration -v

func integrationBuses(t *testing.T) (*Redis, *Redis) {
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
	return NewRedis(a, RedisOptions{Prefix: "itest"}), NewRedis(b, RedisOptions{Prefix: "itest"})
}

// TestIntegrationPubSub 在真 Redis 上验证跨实例广播与结束信号。
func TestIntegrationPubSub(t *testing.T) {
	busA, busB := integrationBuses(t)
	ctx := context.Background()
	taskID := "task-" + time.Now().Format("150405.000")

	ch, cancel := busB.Subscribe(ctx, taskID)
	defer cancel()

	want := agent.Event{Seq: 7, Kind: "tool_result", Tool: "run_cmd", Content: "ok"}
	if err := busA.Publish(ctx, taskID, want); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got=%+v want=%+v", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("真 Redis 上没收到跨实例事件")
	}

	if err := busA.Finish(ctx, taskID); err != nil {
		t.Fatalf("Finish 失败: %v", err)
	}
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("Finish 之后通道应该关闭")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Finish 之后通道没关闭")
	}
}
