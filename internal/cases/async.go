package cases

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// 异步写入的默认参数。
//
// 一个 worker 而不是多个：向量是本地 Ollama 在 CPU 上算的，并发两路只会
// 互相抢核、单条更慢，而队列本身已经能吸收突发。队列 64 条足够——
// 单个 worker 一分钟能写几十条，积压到 64 说明 Milvus 或模型已经挂了。
const (
	defaultQueueSize = 64
	defaultWorkers   = 1
	caseWriteTimeout = 30 * time.Second
)

// Async 把 Add 变成异步写入。
//
// 为什么需要：写一条案例要先算向量（本地 bge-m3 几百毫秒）再插 Milvus，
// 而这段耗时挂在任务的收尾路径上——用户已经看到「修复成功」，连接却还没断。
// 案例库是增强，不该让主链路等它。
//
// 取舍：队列满时丢新的，而不是阻塞。少存一条案例的代价，远小于让修复任务
// 卡在收尾上；丢的时候会记日志并计数，不静默。
type Async struct {
	inner   Store
	jobs    chan Case
	done    chan struct{}
	wg      sync.WaitGroup
	dropped atomic.Int64
	closed  atomic.Bool
}

// AsyncOptions 是异步写入的参数，零值走默认。
type AsyncOptions struct {
	QueueSize int
	Workers   int
}

// NewAsync 包装一个 Store，让 Add 变成「入队即返回」。
//
// 只包装 Add：Recall 必须同步（任务开工前就要结果），Delete / DeleteBefore
// 是运维动作、本来就该等结果。
func NewAsync(inner Store, opt AsyncOptions) *Async {
	size := opt.QueueSize
	if size <= 0 {
		size = defaultQueueSize
	}
	workers := opt.Workers
	if workers <= 0 {
		workers = defaultWorkers
	}

	a := &Async{
		inner: inner,
		jobs:  make(chan Case, size),
		done:  make(chan struct{}),
	}
	for i := 0; i < workers; i++ {
		a.wg.Add(1)
		go a.work()
	}
	return a
}

// Add 实现 Store：非阻塞入队。
//
// 队列满时返回 nil 并记日志——写案例失败不是调用方的错，更不该让
// 已经修好的任务因为「日志存不下」而变成失败。
func (a *Async) Add(_ context.Context, c Case) error {
	if a.closed.Load() {
		return errors.New("案例写入器已关闭")
	}
	select {
	case a.jobs <- c:
		return nil
	default:
		n := a.dropped.Add(1)
		log.Printf("案例写入队列已满，丢弃案例 %s（累计丢弃 %d 条）", c.ID, n)
		return nil
	}
}

// Recall 实现 Store：同步读，不能异步。
func (a *Async) Recall(ctx context.Context, problem string, topK int) ([]Case, error) {
	return a.inner.Recall(ctx, problem, topK)
}

// Delete 实现 Store。
func (a *Async) Delete(ctx context.Context, id string) (int64, error) {
	return a.inner.Delete(ctx, id)
}

// DeleteBefore 实现 Store。
func (a *Async) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return a.inner.DeleteBefore(ctx, cutoff)
}

// Trim 实现 Store：透传。
//
// 和 Add 不同，这里不能异步——它是运维动作，调用方要拿返回值写日志
// （「这轮删了几条」），异步化之后那个数字就没有意义了。
func (a *Async) Trim(ctx context.Context, max int) (int64, error) {
	return a.inner.Trim(ctx, max)
}

// Mode 实现 Store。带上 +async，/healthz 一眼能看出写入是不是排队的。
func (a *Async) Mode() string { return a.inner.Mode() + "+async" }

// Dropped 返回因队列满被丢弃的案例数。
func (a *Async) Dropped() int64 { return a.dropped.Load() }

// Close 先排空队列再关底层实现。
//
// 为什么不能直接关：进程正常退出时（滚动发布、Ctrl-C）队列里可能还有几条
// 没写完的案例。直接关掉等于每次发布都丢最后几条——而「刚修好的那条」
// 恰恰是最该被记住的。
func (a *Async) Close() error {
	if a.closed.Swap(true) {
		return nil // 重复关闭不是错误
	}
	close(a.done)
	a.wg.Wait()
	if n := a.dropped.Load(); n > 0 {
		log.Printf("案例写入器关闭：本次运行共丢弃 %d 条案例（队列曾满）", n)
	}
	return a.inner.Close()
}

// work 是写入循环。
func (a *Async) work() {
	defer a.wg.Done()
	for {
		select {
		case c := <-a.jobs:
			a.write(c)
		case <-a.done:
			// 关闭前把剩下的写完，非阻塞地取，取空就退出
			for {
				select {
				case c := <-a.jobs:
					a.write(c)
				default:
					return
				}
			}
		}
	}
}

// write 写一条案例。失败只记日志：调用方早就走远了，没有地方能报错。
func (a *Async) write(c Case) {
	// 不能用调用方的 ctx：任务结束时它可能已经取消了
	ctx, cancel := context.WithTimeout(context.Background(), caseWriteTimeout)
	defer cancel()

	if err := a.inner.Add(ctx, c); err != nil {
		log.Printf("异步写入案例 %s 失败（丢弃）: %v", c.ID, err)
		return
	}
	log.Printf("案例 %s 已存入案例库", c.ID)
}
