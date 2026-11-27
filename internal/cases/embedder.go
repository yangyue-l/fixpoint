package cases

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

// HashingEmbedder 是字符 n-gram 的哈希向量。
//
// 为什么不是神经网络 embedding：本机模型通道没有 /v1/embeddings 接口。
// 与其塞一个假的「语义检索」进去，不如老实做词面相似度——
// 对「同一个 bug 换个说法再报一次」这个场景，字符 n-gram 已经够用：
// 「折扣边界错误：满 200 应减 30」和「满 500 的折扣没生效」共享大量 n-gram。
//
// 已知局限（写进 README）：同义词、跨语言、改写幅度大的问题召回不出来。
// 那需要真正的 embedding 模型，届时只需替换这个实现。
type HashingEmbedder struct {
	dim int
}

// NewHashingEmbedder 创建哈希向量器。dim 建议 512~1024。
func NewHashingEmbedder(dim int) *HashingEmbedder {
	if dim <= 0 {
		dim = 512
	}
	return &HashingEmbedder{dim: dim}
}

// Name 实现 Embedder。
func (e *HashingEmbedder) Name() string { return "hashing-ngram" }

// Dim 实现 Embedder。
func (e *HashingEmbedder) Dim() int { return e.dim }

// DefaultThreshold 实现 Embedder。
// 词面相似度的分数偏低：同一个 bug 换个说法通常落在 0.4~0.7，0.25 能滤掉明显的噪音。
func (e *HashingEmbedder) DefaultThreshold() float64 { return 0.25 }

// Embed 实现 Embedder：统计 2-gram 与 3-gram 的词频，哈希到固定维度后做 L2 归一化。
//
// 归一化是为了让内积等价于余弦相似度——这样长文本不会仅仅因为「字多」就赢。
func (e *HashingEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	vec := make([]float32, e.dim)
	runes := []rune(normalize(text))
	if len(runes) < 2 {
		return vec, nil
	}

	for n := 2; n <= 3; n++ {
		for i := 0; i+n <= len(runes); i++ {
			gram := string(runes[i : i+n])
			idx := hashIndex(gram, e.dim)
			// 3-gram 更具体，权重高一点
			if n == 3 {
				vec[idx] += 1.5
			} else {
				vec[idx] += 1
			}
		}
	}

	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return vec, nil
	}
	norm := float32(math.Sqrt(sum))
	for i := range vec {
		vec[i] /= norm
	}
	return vec, nil
}

// normalize 小写化并压掉多余空白。
//
// 保留标点：报错信息里的 `>`、`>=`、`nil` 这类符号本身就是判别特征，
// 全清掉反而让不同 bug 变得难以区分。
func normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
			}
			prevSpace = true
			continue
		}
		prevSpace = false
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.TrimSpace(b.String())
}

// hashIndex 把 n-gram 映射到 [0, dim)。
func hashIndex(gram string, dim int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(gram))
	return int(h.Sum32() % uint32(dim))
}

// Cosine 计算两个向量的余弦相似度，仅用于测试与排障。
func Cosine(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(na) * math.Sqrt(nb)))
}
