package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"
)

// Local 是进程内令牌桶，没配 Redis 时兜底。
//
// 已知偏差：多实例部署时每个实例各有一份桶，实际放行量是「配额 × 实例数」。
// 所以配了 Redis 就该用 Redis 实现——这个包不做假装分布式的事。
type Local struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64   // 当前令牌数
	ts     time.Time // 上次结算时间
}

// NewLocal 创建进程内限流器。
func NewLocal() *Local {
	return &Local{buckets: make(map[string]*bucket)}
}

// Mode 实现 Limiter。
func (l *Local) Mode() string { return "local" }

// Allow 实现 Limiter。算法与 Redis 版本逐行对应，方便对照阅读。
func (l *Local) Allow(_ context.Context, key string, limit int) (bool, time.Duration, error) {
	if limit <= 0 {
		return true, 0, nil // 未设配额 = 不限流
	}
	now := time.Now()
	capacity := float64(limit)
	refill := capacity / 60.0 // 每秒补充的令牌数

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: capacity, ts: now}
		l.buckets[key] = b
	}

	if elapsed := now.Sub(b.ts).Seconds(); elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+elapsed*refill)
		b.ts = now
	}

	if b.tokens >= 1 {
		b.tokens--
		return true, 0, nil
	}
	wait := time.Duration((1 - b.tokens) / refill * float64(time.Second))
	return false, wait, nil
}

// Close 实现 Limiter。
func (l *Local) Close() error { return nil }
