package mcpserver

import (
	"context"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/runner"
)

// TestToolsRegistered 用内存传输跑一遍真实握手 + 工具枚举。
// 只验证协议层，不触碰模型，所以不需要 API Key 也能跑。
func TestToolsRegistered(t *testing.T) {
	ctx := context.Background()
	server := New(runner.NewFixer(agent.New(config.Config{}), coord.NewLocalLocker(), nil, config.Config{}))

	clientT, serverT := mcp.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, serverT) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	sess, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("列出工具失败: %v", err)
	}

	names := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
		if tl.Description == "" {
			t.Errorf("工具 %s 缺少描述，客户端无法判断何时调用", tl.Name)
		}
	}

	for _, want := range []string{"fix_bug", "verify_repo"} {
		if !slices.Contains(names, want) {
			t.Errorf("缺少工具 %s，实际注册了 %v", want, names)
		}
	}
}
