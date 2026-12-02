package broker

import (
	"context"
	"sync"

	"github.com/liu/fixpoint/internal/agent"
)

// Local 是进程内实现，单实例可用。
//
// 它存在的意义不是「玩具」：没配 REDIS_ADDR 时整个服务照样能跑通，
// 让人 clone 下来不必先装中间件。但多实例部署必须用 Redis——
// 这个限制写在 README 和简历里，不包装成分布式。
type Local struct {
	mu   sync.RWMutex
	subs map[string]map[chan agent.Event]struct{}
}

// NewLocal 创建进程内事件总线。
func NewLocal() *Local {
	return &Local{subs: make(map[string]map[chan agent.Event]struct{})}
}

// Mode 实现 Bus。
func (l *Local) Mode() string { return "local" }

// Subscribe 实现 Bus。
func (l *Local) Subscribe(_ context.Context, taskID string) (<-chan agent.Event, func()) {
	ch := make(chan agent.Event, subBuffer)

	l.mu.Lock()
	if l.subs[taskID] == nil {
		l.subs[taskID] = make(map[chan agent.Event]struct{})
	}
	l.subs[taskID][ch] = struct{}{}
	l.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			set, ok := l.subs[taskID]
			if !ok {
				return
			}
			if _, exists := set[ch]; exists {
				delete(set, ch)
				close(ch)
			}
			if len(set) == 0 {
				delete(l.subs, taskID)
			}
		})
	}
	return ch, cancel
}

// Publish 实现 Bus。订阅者读得慢时直接丢弃，绝不阻塞 agent。
func (l *Local) Publish(_ context.Context, taskID string, ev agent.Event) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for ch := range l.subs[taskID] {
		select {
		case ch <- ev:
		default:
		}
	}
	return nil
}

// Finish 实现 Bus：关闭该任务的全部订阅通道，让 SSE 连接自然退出。
func (l *Local) Finish(_ context.Context, taskID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ch := range l.subs[taskID] {
		close(ch)
	}
	delete(l.subs, taskID)
	return nil
}

// Close 实现 Bus。
func (l *Local) Close() error { return nil }
