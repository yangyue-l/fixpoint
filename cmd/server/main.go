// Command server 是 fixpoint 的 HTTP 服务入口。
//
// 它把 agent 内核包成异步任务平台：提交任务立即返回 202 并投递队列，
// 执行过程通过 SSE 推流，结果与指标落库。
//
// 默认同进程也消费队列（适合单机开发）；纯 API 实例设 WORKER=false，
// 执行交给 cmd/worker。
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/liu/fixpoint/internal/api"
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
	// 日志在读完配置后再装配：级别与格式来自配置
	obs.Setup(cfg.LogLevel, cfg.LogFormat)
	if envPath != "" {
		slog.Info("已加载本地配置", "path", envPath)
	}
	if err := cfg.Validate(); err != nil {
		log.Fatal("未设置 OPENAI_API_KEY，无法调用模型")
	}

	// 同时监听 SIGTERM：容器编排与 systemd 停实例发的都是它，只监听 Ctrl+C
	// 会让进程被直接打死，下面的 Shutdown 与 Close 一条都执行不到。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.Build(ctx, cfg)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}

	// 执行层：默认与 HTTP 同进程，WORKER=false 时只接 HTTP
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	if cfg.Worker {
		go func() {
			if err := a.Runner().Serve(runCtx, a.Queue); err != nil {
				log.Printf("执行层退出: %v", err)
			}
		}()
	} else {
		log.Println("WORKER=false：本实例只接 HTTP，任务由 cmd/worker 消费")
	}

	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		Handler: api.New(cfg, api.Deps{
			Store:    a.Store,
			Bus:      a.Bus,
			Locker:   a.Locker,
			Cancel:   a.Cancel,
			Queue:    a.Queue,
			Keys:     a.Keys,
			Limiter:  a.Limiter,
			Cases:    a.Cases,
			CaseMode: a.Cases.Mode(),
			Metrics:  a.Metrics,
		}).Router(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// 优雅关闭：先停止接收新请求，再停止消费（未 ack 的消息会被重投）
	go func() {
		<-ctx.Done()
		log.Println("收到退出信号，开始关闭")
		cancelRun()
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("HTTP 服务启动 %s | instance=%s model=%s workers=%d bus=%s lock=%s queue=%s worker=%v",
		cfg.HTTPAddr, cfg.InstanceID, cfg.Model, cfg.MaxWorkers,
		a.Bus.Mode(), a.Locker.Mode(), a.Queue.Mode(), cfg.Worker)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		// 显式关闭而不是 defer：log.Fatalf 会直接 os.Exit，defer 不会跑，
		// 而 Close 要把案例库的异步写队列排空。
		a.Close()
		log.Fatalf("服务异常退出: %v", err)
	}
	a.Close()
	log.Println("已退出")
}
