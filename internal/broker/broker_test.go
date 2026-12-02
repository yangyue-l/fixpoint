package broker

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/liu/fixpoint/internal/agent"
)

// newTestRedis 起一个内存 Redis，返回两个独立客户端——
// 它们模拟「两个服务实例」，用来证明事件确实经过了 Redis 而不是进程内 map。
func newTestRedis(t *testing.T) (*redis.Client, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	opt := &redis.Options{Addr: mr.Addr(), Protocol: 2}
	a := redis.NewClient(opt)
	b := redis.NewClient(opt)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return a, b
}

// TestRedisCrossInstance 是这一期的核心断言：
// A 实例发布的事件，B 实例上的订阅者必须收到。
func TestRedisCrossInstance(t *testing.T) {
	rdbA, rdbB := newTestRedis(t)
	busA := NewRedis(rdbA, RedisOptions{Prefix: "t"})
	busB := NewRedis(rdbB, RedisOptions{Prefix: "t"})

	ctx := context.Background()
	ch, cancel := busB.Subscribe(ctx, "task-1")
	defer cancel()

	want := agent.Event{Seq: 3, Kind: "tool_call", Tool: "read_file", Content: "main.go"}
	if err := busA.Publish(ctx, "task-1", want); err != nil {
		t.Fatalf("发布失败: %v", err)
	}

	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("事件内容不符\n got=%+v\nwant=%+v", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("2s 内没收到跨实例事件，Pub/Sub 没生效")
	}
}

// TestRedisSubscribeIsolation 确认频道按任务分片：别的任务的事件不能串过来。
func TestRedisSubscribeIsolation(t *testing.T) {
	rdbA, rdbB := newTestRedis(t)
	busA := NewRedis(rdbA, RedisOptions{Prefix: "t"})
	busB := NewRedis(rdbB, RedisOptions{Prefix: "t"})

	ctx := context.Background()
	ch, cancel := busB.Subscribe(ctx, "task-mine")
	defer cancel()

	if err := busA.Publish(ctx, "task-other", agent.Event{Seq: 1, Kind: "think"}); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	select {
	case ev := <-ch:
		t.Fatalf("收到了不属于本任务的事件: %+v", ev)
	case <-time.After(300 * time.Millisecond):
		// 正确：什么都没收到
	}
}

// TestRedisFinishClosesChannel 确认 Finish 会让订阅者通道关闭，SSE 才能退出。
func TestRedisFinishClosesChannel(t *testing.T) {
	rdbA, rdbB := newTestRedis(t)
	busA := NewRedis(rdbA, RedisOptions{Prefix: "t"})
	busB := NewRedis(rdbB, RedisOptions{Prefix: "t"})

	ctx := context.Background()
	ch, cancel := busB.Subscribe(ctx, "task-2")
	defer cancel()

	if err := busA.Finish(ctx, "task-2"); err != nil {
		t.Fatalf("Finish 失败: %v", err)
	}

	select {
	case _, open := <-ch:
		if open {
			t.Fatal("Finish 之后应该关闭通道，而不是继续收到事件")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Finish 之后通道没有关闭，SSE 会挂死")
	}
}

// TestRedisPublishDoesNotBlock 确认订阅者积压时发布方不被阻塞。
// 这是刻意的取舍：丢事件只是少一条日志，阻塞发布方等于卡死 agent。
func TestRedisPublishDoesNotBlock(t *testing.T) {
	rdbA, rdbB := newTestRedis(t)
	busA := NewRedis(rdbA, RedisOptions{Prefix: "t"})
	busB := NewRedis(rdbB, RedisOptions{Prefix: "t"})

	ctx := context.Background()
	_, cancel := busB.Subscribe(ctx, "task-3") // 订阅了但从不读取
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < subBuffer*4; i++ {
			_ = busA.Publish(ctx, "task-3", agent.Event{Seq: i, Kind: "think"})
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("订阅者不读时发布被阻塞了，这会让 agent 主循环卡死")
	}
}

// TestLocalBus 确认降级实现行为一致（单实例场景）。
func TestLocalBus(t *testing.T) {
	ctx := context.Background()
	bus := NewLocal()
	if bus.Mode() != "local" {
		t.Fatalf("Mode() = %q", bus.Mode())
	}

	ch, cancel := bus.Subscribe(ctx, "t1")
	defer cancel()

	want := agent.Event{Seq: 1, Kind: "think", Content: "x"}
	if err := bus.Publish(ctx, "t1", want); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got=%+v want=%+v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("进程内总线没收到事件")
	}

	if err := bus.Finish(ctx, "t1"); err != nil {
		t.Fatalf("Finish 失败: %v", err)
	}
	if _, open := <-ch; open {
		t.Fatal("Finish 之后通道应该关闭")
	}
}

// TestRedisMode 确认 Mode 用于启动日志与 /healthz 的展示。
func TestRedisMode(t *testing.T) {
	rdb, _ := newTestRedis(t)
	if got := NewRedis(rdb, RedisOptions{}).Mode(); got != "redis" {
		t.Fatalf("Mode() = %q, want redis", got)
	}
}
