package coord

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// 解锁用 Lua 保证「比较 + 删除」原子。
//
// 为什么不能先 GET 再 DEL：两条命令之间锁可能过期并被别人拿走，
// 那时 DEL 删掉的就是别人的锁。这是分布式锁最经典的错误写法。
var releaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// 续约同理，只有持有者才能延长自己的锁。
var renewScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// Redis 是 Redis 实现的 Locker。
type RedisLocker struct {
	rdb    *redis.Client
	prefix string
}

// NewRedis 创建 Redis 锁。prefix 需与事件总线一致，便于按项目隔离。
func NewRedisLocker(rdb *redis.Client, prefix string) *RedisLocker {
	if prefix == "" {
		prefix = "fixpoint"
	}
	return &RedisLocker{rdb: rdb, prefix: prefix}
}

// Mode 实现 Locker。
func (l *RedisLocker) Mode() string { return "redis" }

func (l *RedisLocker) key(name string) string { return l.prefix + ":lock:" + name }

// Acquire 实现 Locker。
func (l *RedisLocker) Acquire(ctx context.Context, name string, ttl time.Duration) (*Handle, error) {
	if ttl <= 0 {
		return nil, fmt.Errorf("锁 %s 的 TTL 必须大于 0", name)
	}
	key := l.key(name)
	token := uuid.NewString() // 每个持有者唯一，解锁和续约都靠它认人

	ok, err := l.rdb.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, fmt.Errorf("申请锁 %s 失败: %w", name, err)
	}
	if !ok {
		return nil, ErrBusy
	}

	h := &Handle{Key: key, lost: make(chan struct{})}
	stop := make(chan struct{})
	var stopOnce sync.Once
	h.stop = func() { stopOnce.Do(func() { close(stop) }) }

	go watchLost(stop, ttl,
		func(ctx context.Context) (bool, error) {
			n, err := renewScript.Run(ctx, l.rdb, []string{key}, token, ttl.Milliseconds()).Int()
			return n == 1, err
		},
		func() { h.lostOnce.Do(func() { close(h.lost) }) },
	)

	h.release = func(ctx context.Context) error {
		// 释放必须用独立的 context：业务 ctx 往往已超时/取消，
		// 那时若跳过解锁，就只能干等 TTL 过期。
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		n, err := releaseScript.Run(rctx, l.rdb, []string{key}, token).Int()
		if err != nil {
			return fmt.Errorf("释放锁 %s 失败: %w", name, err)
		}
		if n == 0 {
			return ErrLockLost
		}
		return nil
	}
	return h, nil
}

// AcquireWait 实现 Locker。
func (l *RedisLocker) AcquireWait(ctx context.Context, name string, ttl, wait time.Duration) (*Handle, error) {
	return waitAcquire(ctx, name, wait, func(ctx context.Context) (*Handle, error) {
		return l.Acquire(ctx, name, ttl)
	})
}

// Close 实现 Locker。
func (l *RedisLocker) Close() error { return nil }
