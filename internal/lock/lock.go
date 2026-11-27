// Package lock 提供分布式锁，用来把「同一仓库并发提交」从浪费变成串行。
//
// 为什么需要：每个任务都会在仓库上开一个 detached git worktree 并跑 go 编译。
// 同一仓库同时跑两个任务不冲突（worktree 隔离），但白烧一份 CPU，
// 而且两个任务的 diff 会互相干扰。仓库级互斥锁把它变成排队。
//
// 实现要点（面试会问的三点）：
//
//  1. 加锁必须带过期时间（SET NX PX），否则进程被 kill 就永远死锁。
//  2. 解锁必须校验持有者（Lua 脚本 compare-and-delete），
//     否则「A 超时释放、B 拿到锁、A 把 B 的锁删了」这种经典事故会发生。
//  3. 过期时间必须自动续约（看门狗）。一次修复动辄一分钟，
//     固定 TTL 要么太长（死锁窗口大）要么太短（任务跑一半锁没了）。
package lock

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrBusy 表示锁被其它持有者占用（等待超时后仍拿不到）。
var ErrBusy = errors.New("锁被占用")

// ErrLockLost 表示释放时发现锁已经不属于自己（过期或被抢占）。
var ErrLockLost = errors.New("锁已丢失")

// Locker 是加锁入口。
type Locker interface {
	// Acquire 尝试加锁一次，拿不到立即返回 ErrBusy。
	Acquire(ctx context.Context, name string, ttl time.Duration) (*Handle, error)

	// AcquireWait 在 wait 时间内反复重试，超时返回 ErrBusy。
	// wait <= 0 表示只试一次。
	AcquireWait(ctx context.Context, name string, ttl, wait time.Duration) (*Handle, error)

	// Mode 返回实现名，用于启动日志和 /healthz。
	Mode() string

	// Close 释放底层资源。
	Close() error
}

// Handle 是一把已持有的锁。必须 Release，否则只能等 TTL 过期。
type Handle struct {
	Key string // 实际使用的锁 key，排障时看这个

	token    string
	lost     chan struct{}
	lostOnce sync.Once
	stop     func()
	release  func(context.Context) error

	releaseOnce sync.Once
	releaseErr  error
}

// Lost 在锁被判定丢失时关闭。
//
// 为什么要暴露它：锁丢失意味着互斥前提没了，继续改文件可能和另一个任务撞车。
// 调用方应该据此取消任务，而不是假装无事发生。
func (h *Handle) Lost() <-chan struct{} { return h.lost }

// Release 释放锁，可重复调用（只有第一次生效）。
func (h *Handle) Release(ctx context.Context) error {
	h.releaseOnce.Do(func() {
		if h.stop != nil {
			h.stop()
		}
		h.releaseErr = h.release(ctx)
	})
	return h.releaseErr
}

// RepoName 把仓库路径规约成锁名。
//
// 取 hash 而不是直接用路径：Redis key 不该塞进 D:\code\foo\bar 这种带
// 分隔符和大小写差异的字符串；同一路径的不同写法（/ 与 \）规约后也能对齐。
func RepoName(repoRoot string) (string, error) {
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", fmt.Errorf("解析仓库绝对路径失败: %w", err)
	}
	norm := strings.ToLower(filepath.Clean(abs)) // Windows 路径不区分大小写
	sum := sha1.Sum([]byte(norm))
	return "repo:" + hex.EncodeToString(sum[:])[:16], nil
}

// waitAcquire 是「重试直到超时」的公共骨架，两种实现共用。
func waitAcquire(ctx context.Context, name string, wait time.Duration, try func(context.Context) (*Handle, error)) (*Handle, error) {
	deadline := time.Now().Add(wait)
	backoff := 100 * time.Millisecond

	for {
		h, err := try(ctx)
		if err == nil {
			return h, nil
		}
		if !errors.Is(err, ErrBusy) {
			return nil, err
		}
		if wait <= 0 || time.Now().After(deadline) {
			return nil, fmt.Errorf("等待 %s 的锁超时（已等 %s）: %w", name, wait, ErrBusy)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < time.Second {
			backoff *= 2 // 指数退避，避免排队时把 Redis 打满
		}
	}
}

// watchLost 是看门狗：按 ttl/3 续约，发现锁不属于自己就标记丢失。
//
// 网络抖动不算丢失（Redis 短暂不可用时重试），连续失败 3 次才算——
// 那时 key 大概率真的过期了，别的实例可能已经拿到锁。
func watchLost(stop <-chan struct{}, ttl time.Duration, renew func(context.Context) (bool, error), markLost func()) {
	interval := ttl / 3
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	const maxFails = 3

	t := time.NewTicker(interval)
	defer t.Stop()
	fails := 0
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			ok, err := renew(ctx)
			cancel()
			switch {
			case err != nil:
				fails++
				if fails >= maxFails {
					log.Printf("续约锁失败 %d 次，判定锁已丢失: %v", fails, err)
					markLost()
					return
				}
			case !ok:
				log.Printf("续约时发现锁已不属于本实例，判定锁已丢失")
				markLost()
				return
			default:
				fails = 0
			}
		}
	}
}
