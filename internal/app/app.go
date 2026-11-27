// Package app 把所有组件装配起来。
//
// 存在的理由很实际：cmd/server 与 cmd/worker 需要同一套装配
// （存储、Redis、总线、锁、队列、模型引擎），只是入口形态不同。
// 装配逻辑写两遍，迟早出现「worker 连的库和 server 不是同一个」这种事故。
package app

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/auth"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cancel"
	"github.com/liu/codebug/internal/cases"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/metrics"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/ratelimit"
	"github.com/liu/codebug/internal/runner"
	"github.com/liu/codebug/internal/store"
	"github.com/liu/codebug/internal/workspace"
)

// App 是装配好的运行期依赖。
type App struct {
	Cfg     config.Config
	Store   store.Store
	Bus     broker.Bus
	Locker  lock.Locker
	Cancel  cancel.Signal
	Queue   queue.Queue
	Keys    *auth.Set
	Limiter ratelimit.Limiter
	Cases   cases.Store
	Engine  *agent.Engine
	// Metrics 是本进程的指标注册表，API 与 worker 共用同一个：
	// 同进程既接 HTTP 又消费队列时（默认配置），一次抓取就能看到两边的数字。
	Metrics *metrics.Registry

	rdb *redis.Client
}

// Build 按配置装配全部组件。任何一项连不上都直接失败，
// 不静默降级——配了中间件就是奔着多实例去的，悄悄退回单机版会让人排查一整晚。
func Build(ctx context.Context, cfg config.Config) (*App, error) {
	a := &App{Cfg: cfg, Engine: agent.New(cfg), Metrics: metrics.New()}

	// 先把上次进程被 kill 时留下的 worktree 清掉。放在这里而不是各 main 里：
	// server 与 worker 都要做，漏一个就会出现「跑久了建不了 worktree」这种偏门故障。
	sweepWorktrees(ctx)

	st, err := openStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	a.Store = st

	rdb, err := dialRedis(ctx, cfg)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	a.rdb = rdb
	a.Bus = buildBus(cfg, rdb)
	a.Locker = buildLocker(cfg, rdb)
	a.Cancel = buildCancel(cfg, rdb)
	a.Limiter = buildLimiter(cfg, rdb)

	keys, err := buildKeys(cfg)
	if err != nil {
		a.Close()
		return nil, err
	}
	a.Keys = keys

	q, err := buildQueue(cfg)
	if err != nil {
		a.Close()
		return nil, err
	}
	a.Queue = q

	a.Cases = buildCases(ctx, cfg, &a.Cfg)
	return a, nil
}

// Kernel 是「跑一次修复」所需的最小依赖集：模型引擎 + 仓库锁 + 案例库。
//
// 它和 App 的关系是子集，不是替代：HTTP 那套还要存储、队列、鉴权、限流，
// 而 MCP 与 CLI 根本不需要这些。拆开是为了让 `cr fix` 不必先起 MySQL 和
// RabbitMQ——命令行改一行代码却要求先连两个中间件，没人会用。
type Kernel struct {
	Cfg   config.Config
	Cases cases.Store
	Fixer *runner.Fixer

	rdb *redis.Client
}

// BuildKernel 装配 MCP / CLI 用的执行内核。
//
// 与 Build 的差别在失败策略：Redis 连不上这里只降级不退出。
// CLI 是短命进程，「进程内锁」本来就没意义，但至少能跑完这次修复；
// 而 HTTP 那条路（Build）连不上 Redis 必须退出——那边是要多实例的。
func BuildKernel(ctx context.Context, cfg config.Config) *Kernel {
	k := &Kernel{Cfg: cfg}

	rdb, err := dialRedis(ctx, cfg)
	if err != nil {
		log.Printf("连接 Redis 失败，仓库锁退化为进程内实现（本次不与其它进程互斥）: %v", err)
	}
	k.rdb = rdb

	k.Cases = buildCases(ctx, cfg, &k.Cfg)
	k.Fixer = runner.NewFixer(agent.New(k.Cfg), buildLocker(k.Cfg, rdb), k.Cases, k.Cfg)
	return k
}

// Close 释放内核持有的连接。
func (k *Kernel) Close() {
	if k.Cases != nil {
		_ = k.Cases.Close()
	}
	if k.rdb != nil {
		_ = k.rdb.Close()
	}
}

// Runner 用当前依赖构造执行器。
func (a *App) Runner() *runner.Runner {
	return runner.New(runner.Deps{
		Engine:  a.Engine,
		Store:   a.Store,
		Bus:     a.Bus,
		Locker:  a.Locker,
		Cancel:  a.Cancel,
		Cases:   a.Cases,
		Cfg:     a.Cfg,
		Metrics: a.Metrics,
	})
}

// Close 逆序释放资源。
func (a *App) Close() {
	if a.Cases != nil {
		_ = a.Cases.Close()
	}
	if a.Cancel != nil {
		_ = a.Cancel.Close()
	}
	if a.Queue != nil {
		_ = a.Queue.Close()
	}
	if a.rdb != nil {
		_ = a.rdb.Close()
	}
	if a.Store != nil {
		_ = a.Store.Close()
	}
}

// sweepWorktrees 清理被 kill 的进程留下的 worktree。
//
// 门槛取 1 小时：单次任务的硬上限是 30 分钟，超过 1 小时还没收掉的
// worktree 不可能是活着的任务。清理失败只告警——它顶多留下垃圾，
// 不该因此让整个进程起不来。
func sweepWorktrees(ctx context.Context) {
	n, err := workspace.Sweep(ctx, os.TempDir(), time.Hour)
	if err != nil {
		log.Printf("清理遗留 worktree 失败（忽略）: %v", err)
		return
	}
	if n > 0 {
		log.Printf("已清理 %d 个遗留 worktree（上次进程被 kill 留下的）", n)
	}
}

// openStore 优先用 MySQL，未配置 DSN 时退化为内存实现。
// 退化是有意为之：让人可以 clone 下来直接跑，不必先装数据库。
func openStore(ctx context.Context, cfg config.Config) (store.Store, error) {
	if cfg.MySQLDSN == "" {
		log.Println("未配置 MYSQL_DSN，使用内存存储（重启即丢，勿用于生产）")
		return store.NewMemory(), nil
	}
	st, err := store.NewMySQL(ctx, cfg.MySQLDSN)
	if err != nil {
		return nil, fmt.Errorf("初始化存储失败: %w", err)
	}
	log.Println("已连接 MySQL")
	return st, nil
}

// dialRedis 在配置了 REDIS_ADDR 时建立连接并探活。
func dialRedis(ctx context.Context, cfg config.Config) (*redis.Client, error) {
	if !cfg.RedisEnabled() {
		return nil, nil
	}
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.RedisAddr,
		Password:     cfg.RedisPassword,
		DB:           cfg.RedisDB,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
	})
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("连接 Redis 失败: %w", err)
	}
	return rdb, nil
}

// buildBus 按是否连上 Redis 组装事件总线。
func buildBus(cfg config.Config, rdb *redis.Client) broker.Bus {
	if rdb == nil {
		log.Println("未配置 REDIS_ADDR：事件总线退化为进程内实现（仅单实例可用）")
		return broker.NewLocal()
	}
	log.Printf("已连接 Redis %s（前缀 %s）：事件总线走 Pub/Sub", cfg.RedisAddr, cfg.RedisPrefix)
	return broker.NewRedis(rdb, broker.RedisOptions{Prefix: cfg.RedisPrefix})
}

// buildLocker 按是否连上 Redis 组装仓库锁。
func buildLocker(cfg config.Config, rdb *redis.Client) lock.Locker {
	if rdb == nil {
		log.Println("未配置 REDIS_ADDR：仓库锁退化为进程内实现（仅单进程内互斥）")
		return lock.NewLocal()
	}
	log.Printf("仓库锁走 Redis SET NX PX（TTL %s，排队上限 %s）", cfg.RepoLockTTL, cfg.RepoLockWait)
	return lock.NewRedis(rdb, cfg.RedisPrefix)
}

// buildQueue 按是否配置 RABBITMQ_URL 组装任务队列。
func buildQueue(cfg config.Config) (queue.Queue, error) {
	if cfg.RabbitMQURL == "" {
		log.Println("未配置 RABBITMQ_URL：任务队列退化为进程内实现（重启会丢在跑的任务）")
		return queue.NewLocal(cfg.MaxWorkers, 0), nil
	}
	q, err := queue.NewAMQP(queue.AMQPOptions{
		URL:      cfg.RabbitMQURL,
		Queue:    cfg.QueueName,
		Prefetch: cfg.MaxWorkers,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化任务队列失败: %w", err)
	}
	log.Printf("已连接 RabbitMQ（队列 %s，prefetch=%d）", cfg.QueueName, cfg.MaxWorkers)
	return q, nil
}

// buildCancel 按是否连上 Redis 组装取消信号。
//
// 降级后果必须说清楚：进程内实现只能取消本实例上的任务。
// 多实例部署下用户点了取消、任务却跑在别的实例上，这次取消就静默失效了。
func buildCancel(cfg config.Config, rdb *redis.Client) cancel.Signal {
	if rdb == nil {
		log.Println("未配置 REDIS_ADDR：取消信号退化为进程内实现（只能取消本实例上的任务）")
		return cancel.NewLocal()
	}
	return cancel.NewRedis(rdb, cancel.RedisOptions{Prefix: cfg.RedisPrefix})
}

// buildLimiter 按是否连上 Redis 组装限流器。
func buildLimiter(cfg config.Config, rdb *redis.Client) ratelimit.Limiter {
	if rdb == nil {
		log.Printf("未配置 REDIS_ADDR：限流退化为进程内令牌桶（实际放行量 = %d rpm × 实例数）",
			cfg.RateLimitRPM)
		return ratelimit.NewLocal()
	}
	log.Printf("限流走 Redis 令牌桶：通用 %d rpm，提交任务 %d rpm",
		cfg.RateLimitRPM, cfg.TaskRateLimitRPM)
	return ratelimit.NewRedis(rdb, cfg.RedisPrefix)
}

// buildKeys 解析 API Key。空配置不是错误，但必须告警——
// 静默不鉴权是这个项目最容易被忽视的安全问题。
func buildKeys(cfg config.Config) (*auth.Set, error) {
	keys, err := auth.ParseKeys(cfg.APIKeys)
	if err != nil {
		return nil, fmt.Errorf("解析 API_KEYS 失败: %w", err)
	}
	set := auth.New(keys)
	if set.Len() == 0 {
		log.Println("警告：未配置 API_KEYS，/api/v1/* 对任何调用方开放，生产环境必须配置")
		return set, nil
	}
	log.Printf("已启用 API Key 鉴权：%d 个调用方 / %d 把密钥（%s）",
		set.Callers(), set.Len(), strings.Join(set.Names(), ", "))
	return set, nil
}

// buildCases 组装历史案例库。
//
// 连不上 Milvus 不退出，只关掉召回——这是唯一一个「挂了也能照常干活」的组件：
// 案例召回是增强，不是依赖。Redis/MySQL/RabbitMQ 挂了都必须退出，
// 因为它们承载的是正确性（事件、状态、任务不丢），而不是提示质量。
func buildCases(ctx context.Context, cfg config.Config, out *config.Config) cases.Store {
	if !cfg.CasesEnabled() {
		log.Println("未配置 MILVUS_ADDR：历史案例召回关闭（不写也不读）")
		return cases.Noop{}
	}

	emb, err := buildEmbedder(ctx, cfg)
	if err != nil {
		log.Printf("初始化向量模型失败，历史案例召回关闭（不影响修复）: %v", err)
		return cases.Noop{}
	}

	m, err := cases.NewMilvus(ctx, cases.MilvusOptions{
		Addr:       cfg.MilvusAddr,
		Collection: cfg.CaseCollection,
	}, emb)
	if err != nil {
		log.Printf("连接 Milvus 失败，历史案例召回关闭（不影响修复）: %v", err)
		return cases.Noop{}
	}

	// 阈值没显式配置时用 embedder 的推荐值：不同模型的分数分布差很多，
	// 一个全局默认值必然对某一方失效。
	if out.CaseMinScore <= 0 {
		out.CaseMinScore = emb.DefaultThreshold()
	}
	log.Printf("已连接 Milvus %s（集合 %s，向量 %s dim=%d，topK=%d，阈值 %.2f）",
		cfg.MilvusAddr, cfg.CaseCollection, emb.Name(), emb.Dim(), cfg.CaseTopK, out.CaseMinScore)

	// 写入排队：算向量（本地模型几百毫秒）+ 插 Milvus 不该挂在任务收尾上。
	// 召回仍是同步的——任务开工前就要结果。
	return cases.NewAsync(m, cases.AsyncOptions{})
}

// buildEmbedder 按 EMBEDDER 选择向量实现。
func buildEmbedder(ctx context.Context, cfg config.Config) (cases.Embedder, error) {
	switch strings.ToLower(cfg.Embedder) {
	case "", "hashing":
		return cases.NewHashingEmbedder(cfg.EmbeddingDim), nil
	case "ollama":
		emb, err := cases.NewOllama(ctx, cases.OllamaOptions{
			BaseURL: cfg.OllamaURL,
			Model:   cfg.EmbeddingModel,
		})
		if err != nil {
			return nil, err
		}
		log.Printf("向量模型就绪：%s（%d 维，来自 %s）", emb.Name(), emb.Dim(), cfg.OllamaURL)
		return emb, nil
	default:
		return nil, fmt.Errorf("未知的 EMBEDDER %q（可选 hashing / ollama）", cfg.Embedder)
	}
}
