package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liu/fixpoint/internal/agent"
)

// Redis 用 Redis Pub/Sub 实现跨实例事件广播。
//
// 语义边界（必须写清楚，否则用起来会踩坑）：
//   - Pub/Sub 不保存历史。订阅晚于事件发布，那条事件就永远收不到，
//     订阅晚于 Finish，就永远等不到「结束」。所以 SSE 侧必须用
//     「先回放落库步骤 + 定时回查任务状态」兜底，不能只依赖这个通道。
//   - 通道名按任务分片，一个任务的订阅者只收自己的事件。
type Redis struct {
	rdb    *redis.Client
	prefix string
}

// RedisOptions 是 Redis 实现的构造参数。
type RedisOptions struct {
	// Prefix 是 key/channel 的统一前缀，默认 "fixpoint"。
	// 同一个 Redis 被多个项目共用时必须区分，否则事件会串台。
	Prefix string
}

// NewRedis 创建基于 Redis Pub/Sub 的事件总线。
func NewRedis(rdb *redis.Client, opt RedisOptions) *Redis {
	prefix := opt.Prefix
	if prefix == "" {
		prefix = "fixpoint"
	}
	return &Redis{rdb: rdb, prefix: prefix}
}

// Mode 实现 Bus。
func (b *Redis) Mode() string { return "redis" }

// channel 把任务 ID 映射成 Redis 频道名。
func (b *Redis) channel(taskID string) string {
	return b.prefix + ":task:" + taskID + ":ev"
}

// envelope 是 Redis 消息的信封：区分「一条事件」和「任务结束」。
type envelope struct {
	Type  string       `json:"type"`
	Event *agent.Event `json:"event,omitempty"`
}

// Publish 实现 Bus。
func (b *Redis) Publish(ctx context.Context, taskID string, ev agent.Event) error {
	body, err := json.Marshal(envelope{Type: msgEvent, Event: &ev})
	if err != nil {
		return fmt.Errorf("序列化事件失败: %w", err)
	}
	// 发布本身用短超时：Redis 抖动时宁可丢一条实时事件，
	// 也不能让 agent 主循环陪着等——历史在 store 里，客户端重连能补齐。
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := b.rdb.Publish(pubCtx, b.channel(taskID), body).Err(); err != nil {
		return fmt.Errorf("发布事件到 Redis 失败: %w", err)
	}
	return nil
}

// Finish 实现 Bus：广播一条 done 信封，各实例上的订阅者收到后关闭本地通道。
func (b *Redis) Finish(ctx context.Context, taskID string) error {
	body, err := json.Marshal(envelope{Type: msgDone})
	if err != nil {
		return err
	}
	finCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := b.rdb.Publish(finCtx, b.channel(taskID), body).Err(); err != nil {
		return fmt.Errorf("发布结束信号到 Redis 失败: %w", err)
	}
	return nil
}

// Subscribe 实现 Bus。
//
// 关键点：SUBSCRIBE 是异步命令，必须等 Receive 确认订阅生效后再开始转发，
// 否则「订阅已发出、服务端还没登记」这段窗口里的事件会被静默丢掉。
func (b *Redis) Subscribe(ctx context.Context, taskID string) (<-chan agent.Event, func()) {
	out := make(chan agent.Event, subBuffer)
	sub := b.rdb.Subscribe(ctx, b.channel(taskID))

	stop := make(chan struct{})
	var once sync.Once
	cancel := func() { once.Do(func() { close(stop) }) }

	if _, err := sub.Receive(ctx); err != nil {
		// 订阅失败不把错误抛给客户端：SSE 的定时回查会兜住状态，
		// 客户端至少能拿到 done，而不是挂死或 500。
		log.Printf("订阅 Redis 频道失败（任务 %s，将依赖状态回查）: %v", taskID, err)
		go func() {
			defer close(out)
			defer func() { _ = sub.Close() }()
			select {
			case <-stop:
			case <-ctx.Done():
			}
		}()
		return out, cancel
	}

	inner := sub.Channel(redis.WithChannelSize(subBuffer))
	go func() {
		defer close(out)
		defer func() { _ = sub.Close() }()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case m, ok := <-inner:
				if !ok {
					return
				}
				var env envelope
				if err := json.Unmarshal([]byte(m.Payload), &env); err != nil {
					continue
				}
				if env.Type == msgDone {
					return
				}
				if env.Event == nil {
					continue
				}
				select {
				case out <- *env.Event:
				default: // 订阅者读得慢就丢，绝不反压 agent
				}
			}
		}
	}()
	return out, cancel
}

// Close 实现 Bus。
func (b *Redis) Close() error { return nil }
