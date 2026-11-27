// Package queue 负责任务派发：HTTP 层只投递，执行层只消费。
//
// 为什么需要它：一期用 `go s.runTask(...)` 直接起协程，进程一重启，
// 正在跑的任务就凭空消失了——用户看到的是永远停在 running 的任务。
// 换成 MQ 后，消息在 broker 上持久化，消费者死掉未 ack 的消息会被重投，
// 换一个实例接着跑。
//
// 三条设计取舍：
//
//  1. 消息自包含（repo/problem/参数都在消息里），消费者不必回查就能开工。
//     代价是字段变更要考虑旧消息兼容——用 json 默认值兜底。
//  2. 并发闸门从「进程内信号量」搬到「broker 的 prefetch」。
//     信号量只约束单进程；prefetch 约束的是「这个消费者最多压着几条未 ack」，
//     多实例扩容时天然按实例数线性放大。
//  3. 没配 RABBITMQ_URL 时降级为进程内队列，行为和一期一致。
//     clone 下来不装 RabbitMQ 也能跑通，只是重启会丢任务。
package queue

import (
	"context"
	"encoding/json"
)

// Job 是一条待执行的修复任务消息。
//
// 字段刻意冗余于 store.Task：消息自包含，消费者拿到就能开工，
// 也方便在 RabbitMQ 管理界面里直接看清这条消息要干什么。
type Job struct {
	TaskID        string `json:"task_id"`
	Repo          string `json:"repo"`
	Problem       string `json:"problem"`
	MaxIterations int    `json:"max_iterations,omitempty"`
	AllowTestEdit bool   `json:"allow_test_edit,omitempty"`
	// TraceParent 是提交这个任务那次 HTTP 请求的 W3C traceparent。
	//
	// 带着它走队列，worker 才能把自己这段执行接到同一条链路上——
	// 否则「这次慢是慢在 API 还是慢在 worker」只能靠时间戳猜。
	// 老消息没有这个字段，解析失败就当新开一条链路。
	TraceParent string `json:"traceparent,omitempty"`
}

// Handler 处理一条消息。
//
// 返回 nil 表示「已处理」——注意这不等于任务修好了，任务成败写在 store 里。
// 返回 error 只表示基础设施层面的失败（比如任务记录都读不出来），
// 队列会拒绝该消息并转死信，而不是无限重投。
type Handler func(ctx context.Context, job Job) error

// Queue 是任务派发的唯一契约。
type Queue interface {
	// Publish 投递一条任务消息。
	Publish(ctx context.Context, job Job) error

	// Consume 阻塞消费直到 ctx 结束。返回错误表示消费循环本身失败
	// （连接断开且无法重连），调用方决定是否重启。
	Consume(ctx context.Context, h Handler) error

	// Mode 返回实现名，用于启动日志与 /healthz。
	Mode() string

	// Close 释放底层资源。
	Close() error
}

// encode 把 Job 序列化成消息体。
func encode(job Job) ([]byte, error) {
	return json.Marshal(job)
}

// decode 反序列化。旧消息缺少新字段时得到零值，不报错——
// 这样加字段不必同时停掉所有消费者。
func decode(body []byte) (Job, error) {
	var job Job
	err := json.Unmarshal(body, &job)
	return job, err
}
