// Package broker 是跨实例的事件分发层。
//
// 为什么需要它：agent 跑在哪个实例上是调度决定的，SSE 连接却由负载均衡决定。
// 一期用进程内 map 时，用户连 A 实例、任务跑在 B 实例，SSE 就永远收不到事件。
// 二期把事件中心抽象成 Bus，Redis Pub/Sub 实现让任意实例都能订阅任意任务。
//
// 三条设计取舍，都是刻意的：
//
//  1. 事件只当「实时通道」，不当可靠投递。真正的历史在 store 里，
//     SSE 连上来先回放落库步骤再转实时。所以这里丢消息可以接受——
//     丢一条日志远好过为了不丢而把 agent 主循环卡住。
//  2. 订阅者读得慢就丢，绝不阻塞发布方。发布方是 agent 的主循环，
//     阻塞它等于让整条任务卡死。
//  3. Redis 不可用时降级为进程内实现，而不是让服务起不来。
//     降级是有意为之：clone 下来不装 Redis 也能跑通全流程。
package broker

import (
	"context"

	"github.com/liu/fixpoint/internal/agent"
)

// Bus 是事件总线的唯一契约。
//
// 注意 Finish 与 Publish 的区别：Publish 是「还有一条事件」，
// Finish 是「这个任务不会再有事件了」，后者会让订阅者关闭通道。
type Bus interface {
	// Publish 把一条事件广播给所有订阅了该任务的实例。
	// 返回错误只用于告警：实时通道丢事件不影响任务本身的正确性。
	Publish(ctx context.Context, taskID string, ev agent.Event) error

	// Subscribe 订阅某任务的事件流。返回的通道在任务结束（Finish）时关闭，
	// 调用方据此退出。cancel 必须被调用，否则订阅连接不会被回收。
	//
	// 返回值里没有 error：订阅失败时返回一个「只会被 cancel 关闭」的通道，
	// 由调用方（SSE）的定时回查兜底，而不是把错误抛给客户端。
	Subscribe(ctx context.Context, taskID string) (<-chan agent.Event, func())

	// Finish 宣告任务结束，让所有实例上的订阅者关闭通道。
	Finish(ctx context.Context, taskID string) error

	// Mode 返回实现名，用于启动日志和 /healthz。
	Mode() string

	// Close 释放底层资源。
	Close() error
}

const (
	// subBuffer 是每个订阅者的本地缓冲。agent 单步产出不多，
	// 64 足够吸收网络抖动；写满即丢，不阻塞发布方。
	subBuffer = 64

	// 消息信封类型。Redis 的 Pub/Sub 只能发字节，需要自己区分
	// 「一条事件」和「任务结束了」。
	msgEvent = "event"
	msgDone  = "done"
)
