package queue

import (
	"context"
	"errors"
	"log"
	"sync"
)

// ErrQueueFull 表示进程内队列已满。返回错误而不是阻塞，
// 是为了把背压暴露给 HTTP 调用方，而不是让请求无声地挂住。
var ErrQueueFull = errors.New("任务队列已满")

// Local 是进程内队列，行为和一期一致：重启即丢。
//
// 它的价值在于「没装 RabbitMQ 也能跑通全流程」，
// 以及给 Handler 提供一套不依赖中间件的单测环境。
type Local struct {
	jobs    chan Job
	workers int

	mu     sync.RWMutex
	closed bool
}

// NewLocal 创建进程内队列。workers 是并发消费数，buffer 是待处理任务上限。
func NewLocal(workers, buffer int) *Local {
	if workers <= 0 {
		workers = 2
	}
	if buffer <= 0 {
		buffer = 1024
	}
	return &Local{jobs: make(chan Job, buffer), workers: workers}
}

// Mode 实现 Queue。
func (q *Local) Mode() string { return "local" }

// Publish 实现 Queue。
func (q *Local) Publish(_ context.Context, job Job) error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.closed {
		return errors.New("队列已关闭")
	}
	select {
	case q.jobs <- job:
		return nil
	default:
		return ErrQueueFull
	}
}

// Consume 实现 Queue：起 workers 个协程抢同一个 channel，
// 这就是一期那个「信号量 + goroutine」的等价物，只是抽象到了 Queue 接口后面。
func (q *Local) Consume(ctx context.Context, h Handler) error {
	var wg sync.WaitGroup
	for i := 0; i < q.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job, ok := <-q.jobs:
					if !ok {
						return
					}
					if err := h(ctx, job); err != nil {
						log.Printf("任务 %s 处理失败: %v", job.TaskID, err)
					}
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

// Close 实现 Queue。
func (q *Local) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	q.closed = true
	close(q.jobs)
	return nil
}
