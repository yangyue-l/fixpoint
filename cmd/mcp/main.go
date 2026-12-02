// Command mcp 以 stdio 方式启动 MCP Server，供 Cursor / Claude Code 等客户端调用。
//
// 注意：stdio 传输下 stdout 被 JSON-RPC 协议独占，
// 任何 println / fmt.Print 都会污染协议流导致客户端解析失败。
// 所以本文件里所有日志一律走 stderr。
package main

import (
	"context"
	"log"
	"os"
	"os/signal"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/liu/fixpoint/internal/app"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/mcpserver"
)

func main() {
	log.SetOutput(os.Stderr)
	log.SetFlags(0)

	config.LoadDotEnv(".env") // 本地凭据只放 .env，不入库；日志走 stderr，不污染协议
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("[fixpoint] 加载配置失败: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		log.Fatal("[fixpoint] 未设置 OPENAI_API_KEY，无法调用模型")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// 和 HTTP 服务、CLI 共用执行内核：仓库锁 + 历史案例召回都在里面。
	// 编辑器里点一次修复，和后台 worker 抢的是同一把锁。
	k := app.BuildKernel(ctx, cfg)

	server := mcpserver.New(k.Fixer)
	log.Printf("[fixpoint] MCP server 就绪 | model=%s | base=%s", cfg.Model, cfg.BaseURL)

	runErr := server.Run(ctx, &mcp.StdioTransport{})

	// 先关内核再报错退出：log.Fatal 会跳过 defer，
	// 而 Close 要把案例库的异步写队列排空。
	k.Close()
	if runErr != nil {
		log.Fatalf("[fixpoint] 服务退出: %v", runErr)
	}
}
