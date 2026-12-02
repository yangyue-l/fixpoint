package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// allowScript 是令牌桶的原子实现。
//
// 为什么必须用 Lua：读令牌数、算补充、扣减、写回这四步如果分开发命令，
// 两个并发请求会读到同一个旧值，双双放行——限流器在高并发下直接失效。
// Redis 单线程执行脚本，天然把这四步合成一个原子操作。
//
// 时间戳由调用方传入而不是脚本里取 Redis TIME：这样单测能用 miniredis 跑，
// 不必为了测限流去起真 Redis。代价是依赖各实例时钟基本同步（NTP），
// 但对令牌桶来说几毫秒偏差只影响补充量的小数位，可以忽略。
var allowScript = redis.NewScript(`
local cap    = tonumber(ARGV[1])
local refill = tonumber(ARGV[2])
local now    = tonumber(ARGV[3])

local data   = redis.call("HMGET", KEYS[1], "tokens", "ts")
local tokens = tonumber(data[1])
local ts     = tonumber(data[2])
if tokens == nil or ts == nil then
	tokens = cap
	ts = now
end

local delta = now - ts
if delta > 0 then
	tokens = math.min(cap, tokens + delta / 1000.0 * refill)
end

local allowed = 0
local wait    = 0
if tokens >= 1 then
	tokens = tokens - 1
	allowed = 1
else
	wait = math.ceil((1 - tokens) / refill * 1000)
end

redis.call("HSET", KEYS[1], "tokens", tostring(tokens), "ts", tostring(now))
redis.call("PEXPIRE", KEYS[1], math.ceil(cap / refill * 1000) + 1000)

return {allowed, wait}
`)

// Redis 用 Redis 存桶，多实例共享同一份配额。
type Redis struct {
	rdb    *redis.Client
	prefix string
}

// NewRedis 创建 Redis 限流器。prefix 需与事件总线一致，便于按项目隔离。
func NewRedis(rdb *redis.Client, prefix string) *Redis {
	if prefix == "" {
		prefix = "fixpoint"
	}
	return &Redis{rdb: rdb, prefix: prefix}
}

// Mode 实现 Limiter。
func (r *Redis) Mode() string { return "redis" }

// Allow 实现 Limiter。
func (r *Redis) Allow(ctx context.Context, key string, limit int) (bool, time.Duration, error) {
	if limit <= 0 {
		return true, 0, nil // 未设配额 = 不限流
	}
	cap := float64(limit)
	refill := cap / 60.0 // 每秒补充的令牌数

	raw, err := allowScript.Run(ctx, r.rdb,
		[]string{bucketKey(r.prefix, key)},
		cap, refill, time.Now().UnixMilli(),
	).Slice()
	if err != nil {
		return false, 0, fmt.Errorf("限流脚本执行失败: %w", err)
	}
	if len(raw) != 2 {
		return false, 0, fmt.Errorf("限流脚本返回格式异常: %v", raw)
	}

	allowed, _ := raw[0].(int64)
	waitMS, _ := raw[1].(int64)
	return allowed == 1, time.Duration(waitMS) * time.Millisecond, nil
}

// Close 实现 Limiter。连接由外部持有，这里不关。
func (r *Redis) Close() error { return nil }
