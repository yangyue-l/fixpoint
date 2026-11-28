package coord

import (
	"context"
	"log"
	"sync"
	"time"
)

// Local 是进程内实现，只在没配 Redis 时使用。
//
// 它的能力边界必须说清楚：只能取消本进程内跑的任务。
// 多实例部署下用户点了取消、任务却在别的实例上——这个实现看不见，
// 所以 app 层会在降级时打一条明确的告警，而不是悄悄少一个功能。
type LocalSignal struct {
	mu       sync.Mutex
	watchers map[string]map[int]chan struct{} // 任务 → 订阅者
	pending  map[string]time.Time             // 已请求、还没被取走的取消
	seq      int
}

// NewLocal 构造进程内取消信号。
func NewLocalSignal() *LocalSignal {
	return &LocalSignal{
		watchers: make(map[string]map[int]chan struct{}),
		pending:  make(map[string]time.Time),
	}
}

// Mode 实现 Signal。
func (l *LocalSignal) Mode() string { return "local" }

// Request 实现 Signal。
func (l *LocalSignal) Request(_ context.Context, taskID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.pending[taskID] = time.Now()
	l.pruneLocked()

	// 唤醒当前所有订阅者。channel 只在这里关闭，stop 只做摘除，
	// 两边都在同一把锁里，不会出现重复 close 的 panic。
	for id, ch := range l.watchers[taskID] {
		close(ch)
		delete(l.watchers[taskID], id)
	}
	if len(l.watchers[taskID]) == 0 {
		delete(l.watchers, taskID)
	}
	return nil
}

// Watch 实现 Signal。
func (l *LocalSignal) Watch(_ context.Context, taskID string) (<-chan struct{}, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, ok := l.pending[taskID]; ok {
		// 信号早于订阅：直接给一个已关闭的通道，任务一启动就会发现
		closed := make(chan struct{})
		close(closed)
		return closed, func() {}
	}

	ch := make(chan struct{})
	id := l.seq
	l.seq++
	if l.watchers[taskID] == nil {
		l.watchers[taskID] = make(map[int]chan struct{})
	}
	l.watchers[taskID][id] = ch

	stop := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		// 已经被 Request 关掉的通道早已从 map 里摘除，这里只处理「还没被取消」的情况
		delete(l.watchers[taskID], id)
		if len(l.watchers[taskID]) == 0 {
			delete(l.watchers, taskID)
		}
	}
	return ch, stop
}

// pruneLocked 清掉过期的取消标记，避免长期运行时 map 无限增长。
func (l *LocalSignal) pruneLocked() {
	if len(l.pending) < 1024 {
		return
	}
	cutoff := time.Now().Add(-pendingTTL)
	for id, at := range l.pending {
		if at.Before(cutoff) {
			delete(l.pending, id)
		}
	}
}

// Close 实现 Signal。
func (l *LocalSignal) Close() error {
	log.Printf("取消信号（进程内实现）已关闭：剩余 %d 条待消费标记", len(l.pending))
	return nil
}
