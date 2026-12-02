package coord

import (
	"context"
	"fmt"
	"log"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Redis 用「一个 key + 一个同名频道」实现跨实例取消。
//
// 为什么是两样东西而不是一样：
//   - PUBLISH 负责叫醒「现在正在跑」的那个实例，延迟最低；
//   - SET 负责让「还没开始跑」的任务在几秒后取出来时也能看到取消。
//
// 只广播会丢掉排队窗口里的取消，只写 key 则要等下一轮轮询才有反应。
type RedisSignal struct {
	rdb    *redis.Client
	prefix string
}

// RedisOptions 是 Redis 实现的构造参数。
type SignalRedisOptions struct {
	// Prefix 是 key/channel 的统一前缀，默认 "fixpoint"。
	Prefix string
}

// NewRedis 创建基于 Redis 的取消信号。
func NewRedisSignal(rdb *redis.Client, opt SignalRedisOptions) *RedisSignal {
	prefix := opt.Prefix
	if prefix == "" {
		prefix = "fixpoint"
	}
	return &RedisSignal{rdb: rdb, prefix: prefix}
}

// Mode 实现 Signal。
func (r *RedisSignal) Mode() string { return "redis" }

// key 同时充当 key 与频道名：两者语义一致（都是「这个任务被取消了」），
// 拆成两个名字只会让人在排障时多查一次。
func (r *RedisSignal) key(taskID string) string {
	return r.prefix + ":cancel:" + taskID
}

// Request 实现 Signal。
func (r *RedisSignal) Request(ctx context.Context, taskID string) error {
	// 先留痕再广播。反过来的话，「广播已发、订阅者还没登记」这段窗口里
	// 的取消会丢，而窗口长度取决于网络——没法靠调参消除。
	if err := r.rdb.Set(ctx, r.key(taskID), "1", pendingTTL).Err(); err != nil {
		return fmt.Errorf("写入取消标记失败: %w", err)
	}
	if err := r.rdb.Publish(ctx, r.key(taskID), "cancel").Err(); err != nil {
		return fmt.Errorf("广播取消信号失败: %w", err)
	}
	return nil
}

// Watch 实现 Signal。
//
// 顺序很关键：先 SUBSCRIBE 再查标记。
// 反过来的话，「查完标记（还没有）→ 信号发出 → 订阅生效」这段窗口会漏，
// 而这种漏是静默的：任务会照常跑完，用户以为自己点的取消没生效。
func (r *RedisSignal) Watch(ctx context.Context, taskID string) (<-chan struct{}, func()) {
	out := make(chan struct{})
	var once sync.Once
	mark := func() { once.Do(func() { close(out) }) }

	sub := r.rdb.Subscribe(ctx, r.key(taskID))
	if _, err := sub.Receive(ctx); err != nil {
		// 订阅失败不阻塞任务：宁可这次取消靠「重启/超时」兜底，
		// 也不能让修复任务因为取消通道连不上而起不来。
		log.Printf("订阅取消频道失败（任务 %s，本次取消可能不生效）: %v", taskID, err)
		_ = sub.Close()
		return out, func() {}
	}

	exists, err := r.rdb.Exists(ctx, r.key(taskID)).Result()
	if err != nil {
		log.Printf("查询取消标记失败（任务 %s）: %v", taskID, err)
	}
	if exists > 0 {
		// 信号早于订阅，任务一启动就该停
		_ = sub.Close()
		mark()
		return out, func() {}
	}

	inner := sub.Channel(redis.WithChannelSize(1))
	stop := make(chan struct{})
	var stopOnce sync.Once
	cancel := func() { stopOnce.Do(func() { close(stop) }) }

	go func() {
		defer func() { _ = sub.Close() }()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case _, ok := <-inner:
				if !ok {
					return
				}
				mark()
				return
			}
		}
	}()
	return out, cancel
}

// Close 实现 Signal。
func (r *RedisSignal) Close() error { return nil }
