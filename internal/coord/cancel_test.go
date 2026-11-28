package coord

import (
	"context"
	"testing"
	"time"
)

// TestLocalCancelBeforeWatch 覆盖最常见的取消时机：任务还在队列里排队，
// 用户就已经点了取消。信号必须先留存，等任务真的跑起来时立刻生效。
func TestLocalCancelBeforeWatch(t *testing.T) {
	l := NewLocalSignal()
	defer func() { _ = l.Close() }()

	if err := l.Request(context.Background(), "t1"); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	ch, stop := l.Watch(context.Background(), "t1")
	defer stop()

	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("信号早于订阅，Watch 应立即返回已关闭的通道")
	}
}

// TestLocalCancelAfterWatch 覆盖任务正在跑时被取消。
func TestLocalCancelAfterWatch(t *testing.T) {
	l := NewLocalSignal()
	defer func() { _ = l.Close() }()

	ch, stop := l.Watch(context.Background(), "t2")
	defer stop()

	if err := l.Request(context.Background(), "t2"); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("订阅后发出取消，通道应被关闭")
	}
}

// TestLocalIdempotent 确认重复取消不 panic。
// 用户手抖点两次、或者客户端重试，都会走到这里。
func TestLocalIdempotent(t *testing.T) {
	l := NewLocalSignal()
	defer func() { _ = l.Close() }()

	for i := 0; i < 3; i++ {
		if err := l.Request(context.Background(), "t3"); err != nil {
			t.Fatalf("第 %d 次取消失败: %v", i+1, err)
		}
	}
}

// TestLocalStopBeforeCancel 确认订阅被摘除后再取消不会重复 close 通道。
func TestLocalStopBeforeCancel(t *testing.T) {
	l := NewLocalSignal()
	defer func() { _ = l.Close() }()

	ch, stop := l.Watch(context.Background(), "t4")
	stop()
	stop() // 重复 stop 也要安全

	if err := l.Request(context.Background(), "t4"); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	select {
	case <-ch:
		t.Fatal("已经 stop 的订阅不该再被关闭")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestLocalIsolation 确认取消只影响目标任务。
// 这里错了的表现是「取消 A 把 B 也停了」，而且很难复现。
func TestLocalIsolation(t *testing.T) {
	l := NewLocalSignal()
	defer func() { _ = l.Close() }()

	chB, stopB := l.Watch(context.Background(), "B")
	defer stopB()

	if err := l.Request(context.Background(), "A"); err != nil {
		t.Fatalf("发出取消失败: %v", err)
	}

	select {
	case <-chB:
		t.Fatal("取消 A 不该影响 B")
	case <-time.After(50 * time.Millisecond):
	}
}
