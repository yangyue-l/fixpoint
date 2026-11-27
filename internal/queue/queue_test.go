package queue

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestLocalPublishConsume 覆盖进程内队列的基本投递与消费。
func TestLocalPublishConsume(t *testing.T) {
	q := NewLocal(2, 8)
	defer func() { _ = q.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got := make(chan Job, 4)
	go func() {
		_ = q.Consume(ctx, func(_ context.Context, job Job) error {
			got <- job
			return nil
		})
	}()

	for i := 0; i < 3; i++ {
		if err := q.Publish(ctx, Job{TaskID: fmt.Sprintf("t%d", i), Repo: "r"}); err != nil {
			t.Fatalf("投递第 %d 条失败: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		select {
		case job := <-got:
			if job.Repo != "r" {
				t.Fatalf("消息内容不对: %+v", job)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 条消息没被消费", i+1)
		}
	}
}

// TestLocalQueueFull 覆盖背压：队列满了要立刻报错，不能把 HTTP 请求挂住。
func TestLocalQueueFull(t *testing.T) {
	q := NewLocal(1, 1)
	defer func() { _ = q.Close() }()

	ctx := context.Background()
	if err := q.Publish(ctx, Job{TaskID: "a"}); err != nil {
		t.Fatalf("第一条应该投递成功: %v", err)
	}
	if err := q.Publish(ctx, Job{TaskID: "b"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队列满时应返回 ErrQueueFull，实际: %v", err)
	}
}

// TestLocalHandlerErrorKeepsConsuming 确认单条消息处理失败不会拖垮消费循环。
func TestLocalHandlerErrorKeepsConsuming(t *testing.T) {
	q := NewLocal(1, 8)
	defer func() { _ = q.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got := make(chan string, 2)
	go func() {
		_ = q.Consume(ctx, func(_ context.Context, job Job) error {
			got <- job.TaskID
			if job.TaskID == "bad" {
				return errors.New("模拟处理失败")
			}
			return nil
		})
	}()

	_ = q.Publish(ctx, Job{TaskID: "bad"})
	_ = q.Publish(ctx, Job{TaskID: "good"})

	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case id := <-got:
			seen[id] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("只收到 %v，消费循环被单条失败拖垮了", seen)
		}
	}
	if !seen["bad"] || !seen["good"] {
		t.Fatalf("两条消息都应被处理，实际: %v", seen)
	}
}

// TestLocalConsumeStopsOnCancel 确认取消 ctx 后消费循环能退出，
// 否则进程优雅关闭时会一直挂着。
func TestLocalConsumeStopsOnCancel(t *testing.T) {
	q := NewLocal(2, 4)
	defer func() { _ = q.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = q.Consume(ctx, func(context.Context, Job) error { return nil })
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("取消 ctx 后 Consume 没退出")
	}
}

// TestLocalPublishAfterClose 确认关闭后投递会明确报错。
func TestLocalPublishAfterClose(t *testing.T) {
	q := NewLocal(1, 4)
	if err := q.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if err := q.Publish(context.Background(), Job{TaskID: "x"}); err == nil {
		t.Fatal("关闭后投递应该报错")
	}
}

// TestLocalMode 确认 Mode 用于启动日志与 /healthz。
func TestLocalMode(t *testing.T) {
	if got := NewLocal(1, 1).Mode(); got != "local" {
		t.Fatalf("Mode() = %q", got)
	}
}
