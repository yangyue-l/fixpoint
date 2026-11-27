// Command server 是 codebug 的 HTTP 服务入口。
//
// 它把 agent 内核包成异步任务平台：提交任务立即返回，
// 执行过程通过 SSE 推流，结果与指标落库。
//
// 多实例部署：配好 REDIS_ADDR 后，事件总线走 Redis Pub/Sub、
// 仓库锁走 Redis SET NX PX，任意实例都能给任意任务推 SSE。
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/api"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[codebug] ")

	config.LoadDotEnv(".env")
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		log.Fatal("未设置 OPENAI_API_KEY，无法调用模型")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	st, err := openStore(ctx, cfg)
	if err != nil {
		log.Fatalf("初始化存储失败: %v", err)
	}
	defer func() { _ = st.Close() }()

	rdb, err := dialRedis(ctx, cfg)
	if err != nil {
		log.Fatalf("连接 Redis 失败: %v", err)
	}
	if rdb != nil {
		defer func() { _ = rdb.Close() }()
	}
	bus, locker := buildCoordination(cfg, rdb)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.New(agent.New(cfg), cfg, api.Deps{Store: st, Bus: bus, Locker: locker}).Router(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// 优雅关闭：先停止接收新请求，再等正在跑的任务收尾
	go func() {
		<-ctx.Done()
		log.Println("收到退出信号，开始关闭")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("HTTP 服务启动 %s | instance=%s model=%s workers=%d bus=%s lock=%s",
		cfg.HTTPAddr, cfg.InstanceID, cfg.Model, cfg.MaxWorkers, bus.Mode(), locker.Mode())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务异常退出: %v", err)
	}
	log.Println("已退出")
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
		return nil, err
	}
	log.Println("已连接 MySQL")
	return st, nil
}

// dialRedis 在配置了 REDIS_ADDR 时建立连接并探活。
//
// 连不上直接退出，不静默降级：配了 Redis 就是奔着多实例去的，
// 悄悄退回进程内实现会让「跨实例 SSE 收不到事件」这种问题排查一整晚。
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
		return nil, err
	}
	return rdb, nil
}

// buildCoordination 按是否连上 Redis 组装事件总线与锁。
func buildCoordination(cfg config.Config, rdb *redis.Client) (broker.Bus, lock.Locker) {
	if rdb == nil {
		log.Println("未配置 REDIS_ADDR：事件总线与仓库锁退化为进程内实现（仅单实例可用）")
		return broker.NewLocal(), lock.NewLocal()
	}
	log.Printf("已连接 Redis %s（前缀 %s）：事件总线走 Pub/Sub，仓库锁走 SET NX PX",
		cfg.RedisAddr, cfg.RedisPrefix)
	return broker.NewRedis(rdb, broker.RedisOptions{Prefix: cfg.RedisPrefix}),
		lock.NewRedis(rdb, cfg.RedisPrefix)
}
