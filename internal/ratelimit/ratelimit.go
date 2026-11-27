// Package ratelimit 是按调用方的令牌桶限流。
//
// 为什么用令牌桶而不是固定窗口计数：固定窗口在窗口边界会放行两倍流量
// （59 秒打满 + 61 秒再打满），对「提交任务」这种贵操作是致命的。
// 令牌桶允许有界突发、长期速率恒定，正好对上「偶发批量提交」的真实用法。
//
// 两套实现：
//   - Redis：桶存在 Redis 里，多实例共享同一份配额。这是配 Redis 时该用的。
//   - 本地：进程内桶，没配 Redis 时兜底。多实例下每个实例各有一份配额，
//     实际放行量 = 配额 × 实例数——这个偏差必须写进文档，不能假装没有。
package ratelimit

import (
	"context"
	"time"
)

// Limiter 是限流器的唯一契约。
type Limiter interface {
	// Allow 尝试从 key 对应的桶里取一个令牌。
	//
	// limit 是每分钟配额，<= 0 表示不限流。
	// 不放行时第二个返回值给出「建议等待多久再试」，用于 Retry-After。
	Allow(ctx context.Context, key string, limit int) (allowed bool, retryAfter time.Duration, err error)

	// Mode 返回实现名，用于启动日志与 /healthz。
	Mode() string

	// Close 释放底层资源。
	Close() error
}

// bucketKey 拼出桶名。调用方传进来的是「作用域:调用方 ID」，不是明文密钥。
func bucketKey(prefix, key string) string {
	return prefix + ":rl:" + key
}
