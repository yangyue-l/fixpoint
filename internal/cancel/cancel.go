// Package cancel 传递「这个任务不用再跑了」的信号。
//
// 为什么不能只改数据库状态：改库只能拦住还没被取走的任务。
// 已经跑起来的那个正在另一个实例上改文件、跑 go test，
// 必须被主动叫停——否则「点了取消」之后它还会继续烧几分钟 CPU 和 token，
// 最后把一份用户已经不想要的补丁写进案例库。
//
// 实现上刻意和 broker/lock 保持同一形状（接口 + 两套实现 + 降级）：
// 一套进程内实现让单机跑得起来，一套 Redis 实现让多实例真的能取消。
package cancel

import (
	"context"
	"time"
)

// pendingTTL 是取消信号的保留时长。
//
// 信号必须能「留一会儿」：用户点取消时任务可能还在队列里排着，
// 几秒后 worker 才把它取出来。如果信号只广播不留存，
// 这段窗口里的取消会全部丢失——而那恰恰是最常见的取消时机。
const pendingTTL = 24 * time.Hour

// Signal 是取消信号的唯一契约。
type Signal interface {
	// Request 发出取消信号。必须幂等：重复取消不是错误。
	// 对还没开始跑的任务同样有效——信号会保留 pendingTTL。
	Request(ctx context.Context, taskID string) error

	// Watch 返回一个在收到取消信号时关闭的通道。
	// 如果信号在 Watch 之前就已经发出，通道会立刻是关闭状态。
	// 返回的 stop 必须调用，否则订阅不会回收。
	Watch(ctx context.Context, taskID string) (<-chan struct{}, func())

	// Mode 返回实现名，用于启动日志和 /healthz。
	Mode() string

	// Close 释放底层资源。
	Close() error
}
