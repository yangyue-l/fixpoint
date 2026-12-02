package app

import (
	"context"
	"strings"
	"testing"

	"github.com/liu/fixpoint/internal/config"
)

// TestBuildKeysModes 覆盖密钥装配的三条分支。
//
// 空配置不报错但要能看出「没鉴权」（启动时会告警）；写错配置必须启动失败——
// 带着半吊子配置跑起来，表现是「有些调用方 401、有些通」，比直接挂掉更难查。
func TestBuildKeysModes(t *testing.T) {
	set, err := buildKeys(config.Config{})
	if err != nil {
		t.Fatalf("空配置不该报错: %v", err)
	}
	if set.Len() != 0 {
		t.Fatalf("空配置应该没有密钥，实际 %d 把", set.Len())
	}

	if _, err := buildKeys(config.Config{APIKeys: "demo:k1:abc"}); err == nil {
		t.Fatal("非法配额应该在启动时就报错")
	}

	set, err = buildKeys(config.Config{APIKeys: "demo:s1:600:10,ci:s2:120:5"})
	if err != nil {
		t.Fatalf("正常配置不该报错: %v", err)
	}
	if set.Callers() != 2 {
		t.Fatalf("应该有 2 个调用方，实际 %d", set.Callers())
	}
	if got := strings.Join(set.Names(), ","); got != "demo,ci" {
		t.Fatalf("调用方名字不对: %q", got)
	}
}

// TestBuildEmbedderSelects 确认 embedder 的选择与「未知值直接报错」。
// 静默回落到默认值会让「我以为在用真模型」变成一个查不出来的错觉。
func TestBuildEmbedderSelects(t *testing.T) {
	ctx := context.Background()

	emb, err := buildEmbedder(ctx, config.Config{})
	if err != nil {
		t.Fatalf("默认应该能起哈希向量: %v", err)
	}
	if emb.Name() != "hashing-ngram" {
		t.Fatalf("默认 embedder 不对: %s", emb.Name())
	}
	if emb.DefaultThreshold() != 0.25 {
		t.Fatalf("哈希向量的阈值应为 0.25，实际 %v", emb.DefaultThreshold())
	}

	if _, err := buildEmbedder(ctx, config.Config{Embedder: "nope"}); err == nil {
		t.Fatal("未知 embedder 应该报错")
	}
}

// TestLocalFallbacks 确认没配中间件时各组件都退化为进程内实现。
//
// 退化本身是设计（clone 下来不装 Redis 也能跑），但必须能一眼看出来——
// /healthz 和 /metrics 展示的就是这些 Mode()。
func TestLocalFallbacks(t *testing.T) {
	cfg := config.Config{}

	if got := buildBus(cfg, nil).Mode(); got != "local" {
		t.Fatalf("事件总线应退化为 local，实际 %s", got)
	}
	if got := buildLocker(cfg, nil).Mode(); got != "local" {
		t.Fatalf("仓库锁应退化为 local，实际 %s", got)
	}
	if got := buildCancel(cfg, nil).Mode(); got != "local" {
		t.Fatalf("取消信号应退化为 local，实际 %s", got)
	}
	if got := buildLimiter(cfg, nil).Mode(); got != "local" {
		t.Fatalf("限流器应退化为 local，实际 %s", got)
	}
}

// TestBuildCasesDisabled 确认没配 Milvus 时返回空实现而不是 nil。
//
// 返回 nil 的话调用方得到处写判空；空实现的行为（召回永远是空）是可预期的。
func TestBuildCasesDisabled(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{}
	cs := buildCases(ctx, cfg, &cfg)
	if cs.Mode() != "off" {
		t.Fatalf("未配置 Milvus 应为 off，实际 %s", cs.Mode())
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("空实现关闭不该报错: %v", err)
	}
}

// TestDialRedisDisabled 确认没配 REDIS_ADDR 时返回 (nil, nil) 而不是错误。
func TestDialRedisDisabled(t *testing.T) {
	rdb, err := dialRedis(context.Background(), config.Config{})
	if err != nil {
		t.Fatalf("未配置 Redis 不该报错: %v", err)
	}
	if rdb != nil {
		t.Fatal("未配置 Redis 应返回 nil 客户端")
	}
}

// TestOpenStoreMemoryFallback 确认没配 DSN 时退化为内存存储。
func TestOpenStoreMemoryFallback(t *testing.T) {
	st, err := openStore(context.Background(), config.Config{})
	if err != nil {
		t.Fatalf("内存存储不该初始化失败: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.Stats(context.Background()); err != nil {
		t.Fatalf("内存存储应该可用: %v", err)
	}
}
