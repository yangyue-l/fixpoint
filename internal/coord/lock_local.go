package coord

import (
	"context"
	"sync"
	"time"
)

// LocalLocker 是进程内锁，只在没配 Redis 时兜底。
//
// 它保证的只有「同进程内互斥」：多实例部署时完全失效。
// 好处是进程崩了锁自动消失，不像 Redis 需要等 TTL——单实例下反而更省心。
type LocalLocker struct {
	mu   sync.Mutex
	held map[string]struct{}
}

// NewLocalLocker 创建进程内锁。
func NewLocalLocker() *LocalLocker {
	return &LocalLocker{held: make(map[string]struct{})}
}

// Mode 实现 Locker。
func (l *LocalLocker) Mode() string { return "local" }

// Acquire 实现 Locker。ttl 在进程内实现里无意义，保留参数是为了接口一致。
func (l *LocalLocker) Acquire(_ context.Context, name string, _ time.Duration) (*Handle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[name]; ok {
		return nil, ErrBusy
	}
	l.held[name] = struct{}{}

	return &Handle{
		Key:  name,
		lost: make(chan struct{}), // 进程内锁不会「丢失」，永不关闭
		stop: func() {},
		release: func(context.Context) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			delete(l.held, name)
			return nil
		},
	}, nil
}

// AcquireWait 实现 Locker。
func (l *LocalLocker) AcquireWait(ctx context.Context, name string, ttl, wait time.Duration) (*Handle, error) {
	return waitAcquire(ctx, name, wait, func(ctx context.Context) (*Handle, error) {
		return l.Acquire(ctx, name, ttl)
	})
}

// Close 实现 Locker。
func (l *LocalLocker) Close() error { return nil }
