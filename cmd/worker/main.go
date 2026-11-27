// Command worker 是纯执行层入口：只消费任务队列，不接 HTTP。
//
// 为什么单独一个二进制：agent 跑一次要起 git worktree 并编译整个仓库，
// 是重 CPU 活儿；HTTP 层是轻 I/O。两者绑在一起，扩容只能按 CPU 扩 API 实例，
// 浪费且互相拖累。拆开后 worker 可以独立横向扩，API 实例保持无状态。
//
// 任务提交到哪个实例、最终被哪个 worker 执行，由 RabbitMQ 决定；
// SSE 靠 Redis Pub/Sub 跨实例送达，所以用户连任意 API 实例都能看到进度。
package main

import (
	"context"
	"log"
	"os"
	"os/signal"

	"github.com/liu/codebug/internal/app"
	"github.com/liu/codebug/internal/config"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[codebug-worker] ")

	config.LoadDotEnv(".env")
	cfg := config.Load()
	cfg.Worker = true // worker 二进制的唯一职责就是消费

	if err := cfg.Validate(); err != nil {
		log.Fatal("未设置 OPENAI_API_KEY，无法调用模型")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	a, err := app.Build(ctx, cfg)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}
	defer a.Close()

	log.Printf("worker 启动 | instance=%s queue=%s prefetch=%d", cfg.InstanceID, a.Queue.Mode(), cfg.MaxWorkers)
	if err := a.Runner().Serve(ctx, a.Queue); err != nil {
		log.Fatalf("执行层退出: %v", err)
	}
	log.Println("已退出")
}
