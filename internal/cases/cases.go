// Package cases 是历史修复案例库。
//
// 定位（这条边界很重要，写错就变成过度设计）：
// 它**不做代码检索**——那是 regex + glob 的事，向量检索找不出「第 42 行的边界写错了」。
// 它做的是「同一个坑别再踩第二遍」：把修成功的问题 + 结论 + 补丁存下来，
// 新任务开工前先召回几条相似案例，作为提示塞进 prompt。
//
// 向量从哪来：本机模型通道没有 /v1/embeddings（实测 404），
// 所以默认用字符 n-gram 哈希向量做词面相似度，不假装是语义检索。
// Embedder 是接口，将来接上真正的 embedding 服务只需换一个实现。
package cases

import (
	"context"
	"strings"
	"time"
)

// 单字段截断上限。案例是「提示」，不是「备份」——
// 一条 diff 塞几万字符进 prompt 只会把上下文挤爆。
const (
	maxProblem = 4000
	maxSummary = 2000
	maxDiff    = 4000
	maxRepo    = 500
)

// Case 是一条历史修复案例。
type Case struct {
	ID        string  `json:"id"` // 对应 task ID
	Repo      string  `json:"repo"`
	Problem   string  `json:"problem"`
	Summary   string  `json:"summary"` // 模型最终结论
	Diff      string  `json:"diff"`    // 补丁（已截断）
	Steps     int     `json:"steps"`
	ElapsedMS int64   `json:"elapsed_ms"`
	CreatedAt int64   `json:"created_at"` // Unix 秒
	Score     float32 `json:"score,omitempty"`
}

// Store 是案例库的唯一契约。
type Store interface {
	// Add 写入一条案例。
	Add(ctx context.Context, c Case) error
	// Recall 召回与 problem 最相似的 topK 条案例，按相似度降序。
	Recall(ctx context.Context, problem string, topK int) ([]Case, error)
	// Delete 下架一条案例，返回实际删掉的条数。
	//
	// 案例是「下次给模型看的教材」，教错了比没有更糟：一条错误的案例会一直
	// 影响后续所有相似任务，而人只能干看着。所以必须能撤。
	Delete(ctx context.Context, id string) (int64, error)
	// DeleteBefore 清理早于 cutoff 的案例，返回实际删掉的条数。
	DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error)
	// Trim 把案例总数压到 max 条以内，删掉最旧的那些，返回删掉的条数。
	//
	// 保留期管的是「太老的」，管不了「太多的」：一个高频使用的实例，
	// 三个月内的案例就能堆到几万条，而它们全都还「没过期」。
	// 后果不是存储贵，是召回变慢、噪声变多——每次开工都要在一堆
	// 陈年案例里挑三条，挑中的概率并不会因为池子变大而提高。
	// max <= 0 表示不限。
	Trim(ctx context.Context, max int) (int64, error)
	// Mode 返回实现名，用于启动日志与 /healthz。
	Mode() string
	// Close 释放底层资源。
	Close() error
}

// Embedder 把文本变成定长向量。
//
// 带 ctx 和 error 是因为真实实现要发网络请求（本地 Ollama）；
// 早期版本签名是 `Embed(text) []float32`，接上真模型后没法表达「模型没起来」，
// 只能返回零向量——那会让召回静默失效，比报错更糟。
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	Dim() int
	Name() string
	// DefaultThreshold 是该 embedder 的推荐相似度阈值。
	//
	// 为什么阈值属于 embedder 而不是全局配置：不同模型的分数分布完全不同——
	// 哈希 n-gram 的「相似」大概 0.4~0.7，bge-m3 的「无关」就已经 0.5 以上。
	// 用一个全局默认值必然对某一方失效。
	DefaultThreshold() float64
}

// Noop 是不启用案例库时的空实现。
//
// 它比「返回 nil 让调用方判空」好：调用方不需要到处写 if store != nil，
// 而且行为（召回永远是空）是可预期的。
type Noop struct{}

// Add 实现 Store。
func (Noop) Add(context.Context, Case) error { return nil }

// Recall 实现 Store。
func (Noop) Recall(context.Context, string, int) ([]Case, error) { return nil, nil }

// Delete 实现 Store。
func (Noop) Delete(context.Context, string) (int64, error) { return 0, nil }

// DeleteBefore 实现 Store。
func (Noop) DeleteBefore(context.Context, time.Time) (int64, error) { return 0, nil }

// Trim 实现 Store。
func (Noop) Trim(context.Context, int) (int64, error) { return 0, nil }

// Mode 实现 Store。
func (Noop) Mode() string { return "off" }

// Close 实现 Store。
func (Noop) Close() error { return nil }

// truncate 按字节截断，保证不切断 UTF-8 字符。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// 从 max 往回找第一个 UTF-8 起始字节
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "\n…（已截断）"
}
