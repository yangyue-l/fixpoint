package cases

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Ollama 用本地 Ollama 跑 embedding 模型（默认 bge-m3）。
//
// 为什么用本地模型而不是调云服务：修 bug 的问题描述里常常带着内部代码、
// 报错栈、表名，这些不该发给第三方。bge-m3 支持中英混排、1024 维，
// 在本机 CPU 上跑一条几百字的文本也就几百毫秒，完全够用。
//
// 与 HashingEmbedder 的关系：那个是「没有模型时的兜底」，这个是「有模型时的正解」。
// 两者的向量空间完全不同（1024 维 vs 512 维），不能混用一个集合——
// Milvus 那边有维度校验挡着。
type Ollama struct {
	baseURL string
	model   string
	http    *http.Client
	dim     int
}

// OllamaOptions 是构造参数。
type OllamaOptions struct {
	BaseURL string        // 默认 http://127.0.0.1:11434
	Model   string        // 默认 bge-m3
	Timeout time.Duration // 单次请求超时，默认 30s
}

// NewOllama 连接 Ollama 并探测向量维度。
//
// 启动时发一次真实请求而不是只 ping /api/tags：
// 一是把模型加载进内存（首次调用要几秒，不该让第一个任务承担），
// 二是维度必须实测——写死 1024 的话，换个模型就悄悄错位了。
func NewOllama(ctx context.Context, opt OllamaOptions) (*Ollama, error) {
	if opt.BaseURL == "" {
		opt.BaseURL = "http://127.0.0.1:11434"
	}
	if opt.Model == "" {
		opt.Model = "bge-m3"
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 30 * time.Second
	}

	o := &Ollama{
		baseURL: strings.TrimRight(opt.BaseURL, "/"),
		model:   opt.Model,
		http:    &http.Client{Timeout: opt.Timeout},
	}

	// 探测请求可能赶上模型冷加载，给足时间
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	vec, err := o.Embed(probeCtx, "fixpoint 向量维度探测")
	if err != nil {
		return nil, fmt.Errorf("连接 Ollama 失败（模型 %s）: %w", opt.Model, err)
	}
	if len(vec) == 0 {
		return nil, errors.New("Ollama 返回了空向量，无法确定维度")
	}
	o.dim = len(vec)
	return o, nil
}

// Name 实现 Embedder。
func (o *Ollama) Name() string { return "ollama:" + o.model }

// Dim 实现 Embedder。
func (o *Ollama) Dim() int { return o.dim }

// DefaultThreshold 实现 Embedder。
//
// 神经向量的分数普遍偏高：实测 bge-m3 下「同一 bug 换说法」约 0.77，
// 「完全无关的两个问题」也有 0.57（中文短文本的基线相似度本就高）。
// 所以阈值取 0.62，卡在两者之间。
func (o *Ollama) DefaultThreshold() float64 { return 0.62 }

// Embed 实现 Embedder，走 Ollama 的 /api/embed（批量接口，单条也能用）。
func (o *Ollama) Embed(ctx context.Context, text string) ([]float32, error) {
	// 空文本不发请求：模型对空输入的行为不统一，直接给零向量更可预期
	if strings.TrimSpace(text) == "" {
		return make([]float32, o.dim), nil
	}

	payload, err := json.Marshal(map[string]any{"model": o.model, "input": text})
	if err != nil {
		return nil, fmt.Errorf("序列化请求失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/api/embed", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Ollama 失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Ollama 返回 HTTP %d: %s", resp.StatusCode, clip(string(raw), 300))
	}

	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
		Error      string      `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w (%s)", err, clip(string(raw), 200))
	}
	if out.Error != "" {
		return nil, fmt.Errorf("Ollama 报错: %s", out.Error)
	}
	if len(out.Embeddings) == 0 || len(out.Embeddings[0]) == 0 {
		return nil, errors.New("Ollama 返回空向量")
	}
	return out.Embeddings[0], nil
}
