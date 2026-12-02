// Command worker 是纯执行层入口：只消费任务队列，不接业务 HTTP。
//
// 为什么单独一个二进制：agent 跑一次要起 git worktree 并编译整个仓库，
// 是重 CPU 活儿；HTTP 层是轻 I/O。两者绑在一起，扩容只能按 CPU 扩 API 实例，
// 浪费且互相拖累。拆开后 worker 可以独立横向扩，API 实例保持无状态。
//
// 任务提交到哪个实例、最终被哪个 worker 执行，由 RabbitMQ 决定；
// SSE 靠 Redis Pub/Sub 跨实例送达，所以用户连任意 API 实例都能看到进度。
//
// 它仍然可以暴露 /metrics（WORKER_METRICS_ADDR）：只读端口，与业务 HTTP 无关。
// 不暴露的话，「worker 处理了多少、现在几个在跑」就只能靠数日志。
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/liu/fixpoint/internal/app"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/obs"
)

func main() {
	envPath := config.LoadDotEnv(".env")
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	cfg.Worker = true // worker 二进制的唯一职责就是消费
	obs.Setup(cfg.LogLevel, cfg.LogFormat)
	if envPath != "" {
		slog.Info("已加载本地配置", "path", envPath)
	}

	if err := cfg.Validate(); err != nil {
		log.Fatal("未设置 OPENAI_API_KEY，无法调用模型")
	}

	// 同时监听 SIGTERM：worker 通常由编排系统管理，只认 Ctrl+C 会导致
	// 停实例时进程被直接杀掉，未 ack 的消息全靠心跳超时才重投。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.Build(ctx, cfg)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}

	metricsSrv := startMetricsServer(cfg, a)

	log.Printf("worker 启动 | instance=%s queue=%s prefetch=%d", cfg.InstanceID, a.Queue.Mode(), cfg.MaxWorkers)
	runErr := a.Runner().Serve(ctx, a.Queue)

	// 优雅关闭指标端口：先停止接收抓取，再退出
	if metricsSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = metricsSrv.Shutdown(shutCtx)
	}

	// 显式关闭而不是 defer：log.Fatalf 会直接 os.Exit，defer 不会跑，
	// 而 Close 要把案例库的异步写队列排空——不排空就等于每次异常退出都丢案例。
	a.Close()
	if runErr != nil {
		log.Fatalf("执行层退出: %v", runErr)
	}
	log.Println("已退出")
}

// startMetricsServer 在单独的只读端口上暴露 /metrics 与 /healthz。
//
// 只读是刻意的：worker 不接业务请求，这个端口不该成为第二个攻击面。
// 未配置地址时返回 nil——同一台机器起多个 worker 会抢端口，
// 要不要暴露由部署方式决定，而不是默认开一个。
func startMetricsServer(cfg config.Config, a *app.App) *http.Server {
	if cfg.WorkerMetricsAddr == "" {
		log.Println("未配置 WORKER_METRICS_ADDR：worker 不暴露指标端口（指标仍可在日志里看到任务流水）")
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"status":"ok","role":"worker","instance":"` + cfg.InstanceID + `"}`))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		a.Metrics.Export(&b)
		if st, err := a.Store.Stats(r.Context()); err == nil {
			obs.WriteTaskStats(&b, st.Succeeded, st.Failed, st.Inflight)
		} else {
			log.Printf("采集任务指标失败（本次只输出进程内指标）: %v", err)
		}
		obs.WriteInstanceInfo(&b, []string{
			"instance", cfg.InstanceID,
			"model", cfg.Model,
			"worker", "true",
			"bus", a.Bus.Mode(),
			"lock", a.Locker.Mode(),
			"queue", a.Queue.Mode(),
			"cancel", a.Cancel.Mode(),
			"cases", a.Cases.Mode(),
		})
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
	})

	srv := &http.Server{
		Addr:              cfg.WorkerMetricsAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("worker 指标端口 %s（/metrics、/healthz）", cfg.WorkerMetricsAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("指标端口异常退出（不影响任务执行）: %v", err)
		}
	}()
	_ = srv
	return srv
}
