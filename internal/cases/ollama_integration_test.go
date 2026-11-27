package cases

import (
	"context"
	"os"
	"testing"
	"time"
)

// 打本机 Ollama 的集成测试。未设置 OLLAMA_URL 时自动跳过。
//
//   ollama serve
//   ollama pull bge-m3
//   $env:OLLAMA_URL="http://127.0.0.1:11434"
//   go test ./internal/cases/ -run Ollama -v

func newTestOllama(t *testing.T) *Ollama {
	t.Helper()
	url := os.Getenv("OLLAMA_URL")
	if url == "" {
		t.Skip("未设置 OLLAMA_URL，跳过本地向量模型集成测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	o, err := NewOllama(ctx, OllamaOptions{
		BaseURL: url,
		Model:   os.Getenv("EMBEDDING_MODEL"), // 空则用默认 bge-m3
	})
	if err != nil {
		t.Fatalf("初始化 Ollama embedder 失败: %v", err)
	}
	return o
}

// TestOllamaShape 确认维度与命名。
func TestOllamaShape(t *testing.T) {
	o := newTestOllama(t)
	if o.Dim() <= 0 {
		t.Fatalf("维度探测失败: %d", o.Dim())
	}
	if o.Name() == "" || o.Name() == "ollama:" {
		t.Fatalf("Name() 异常: %q", o.Name())
	}
	v, err := o.Embed(context.Background(), "折扣边界错误")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	if len(v) != o.Dim() {
		t.Fatalf("返回维度 %d 与 Dim() %d 不一致", len(v), o.Dim())
	}
	t.Logf("模型 %s，维度 %d，推荐阈值 %.2f", o.Name(), o.Dim(), o.DefaultThreshold())
}

// TestOllamaSemanticSeparation 是这层存在的意义：
// 真模型要能把「同一个 bug 换说法」和「完全无关的问题」分开。
//
// 这也是它相对哈希向量的价值所在——哈希向量只能对词面重合敏感，
// 「折扣没生效」和「满 500 没减钱」在字面上几乎不重合，语义上却是同一件事。
func TestOllamaSemanticSeparation(t *testing.T) {
	o := newTestOllama(t)
	ctx := context.Background()

	base, err := o.Embed(ctx, "折扣边界错误：满 200 应减 30，但临界值没享受折扣")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	// 换说法、字面几乎不重合，但语义相同
	same, err := o.Embed(ctx, "满 500 的订单少减了钱，打折的判断条件写错了")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	// 完全无关
	other, err := o.Embed(ctx, "Kubernetes pod 调度失败，节点资源不足")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}

	sameScore := Cosine(base, same)
	otherScore := Cosine(base, other)
	t.Logf("相似=%.4f 无关=%.4f 阈值=%.2f", sameScore, otherScore, o.DefaultThreshold())

	if sameScore <= otherScore {
		t.Fatalf("语义相近的得分（%.4f）应高于无关问题（%.4f）", sameScore, otherScore)
	}
	if sameScore < float32(o.DefaultThreshold()) {
		t.Fatalf("语义相近的得分（%.4f）低于推荐阈值（%.2f），阈值定高了", sameScore, o.DefaultThreshold())
	}
}

// TestOllamaEmptyInput 确认空输入不发请求、直接给零向量。
func TestOllamaEmptyInput(t *testing.T) {
	o := newTestOllama(t)
	v, err := o.Embed(context.Background(), "   ")
	if err != nil {
		t.Fatalf("空输入不该报错: %v", err)
	}
	if len(v) != o.Dim() {
		t.Fatalf("空输入应返回 %d 维零向量，实际 %d", o.Dim(), len(v))
	}
	for _, x := range v {
		if x != 0 {
			t.Fatal("空输入应返回零向量")
		}
	}
}

// TestOllamaBadURL 确认连不上时明确报错，而不是返回零向量静默失效。
func TestOllamaBadURL(t *testing.T) {
	if os.Getenv("OLLAMA_URL") == "" {
		t.Skip("未设置 OLLAMA_URL，跳过")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := NewOllama(ctx, OllamaOptions{BaseURL: "http://127.0.0.1:1", Timeout: 2 * time.Second}); err == nil {
		t.Fatal("连不上时应该报错")
	}
}
