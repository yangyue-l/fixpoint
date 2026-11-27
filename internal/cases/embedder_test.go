package cases

import (
	"context"
	"math"
	"strings"
	"testing"
)

// embed 是测试用的辅助函数：向量计算失败就直接失败。
func embed(t *testing.T, e Embedder, s string) []float32 {
	t.Helper()
	v, err := e.Embed(context.Background(), s)
	if err != nil {
		t.Fatalf("Embed(%q) 失败: %v", s, err)
	}
	return v
}

// TestHashingEmbedderShape 确认向量维度正确且已归一化。
//
// 归一化不是可选项：内积检索只有在向量等长时才等价于余弦相似度，
// 否则「字多」的文本会仅仅因为模长大而胜出。
func TestHashingEmbedderShape(t *testing.T) {
	e := NewHashingEmbedder(256)
	v := embed(t, e, "折扣边界错误：满 200 应减 30")

	if len(v) != 256 {
		t.Fatalf("维度应为 256，实际 %d", len(v))
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	norm = math.Sqrt(norm)
	if math.Abs(norm-1) > 1e-4 {
		t.Fatalf("向量未归一化，模长 = %f", norm)
	}
}

// TestHashingEmbedderSimilarity 覆盖词面相似度：同一 bug 的不同说法要彼此接近。
func TestHashingEmbedderSimilarity(t *testing.T) {
	e := NewHashingEmbedder(512)

	base := embed(t, e, "折扣边界错误：满 200 应减 30、满 500 应减 80，但临界值没享受折扣")
	same := embed(t, e, "满 500 的折扣没生效，折扣边界判断写错了")
	other := embed(t, e, "用户模块空指针 panic，nil map 赋值")

	sameScore := Cosine(base, same)
	otherScore := Cosine(base, other)

	if sameScore <= otherScore {
		t.Fatalf("相似问题得分应高于无关问题：相似=%.3f 无关=%.3f", sameScore, otherScore)
	}
	if sameScore < 0.2 {
		t.Fatalf("相似问题得分过低（%.3f），n-gram 哈希可能没生效", sameScore)
	}
}

// TestHashingEmbedderDeterministic 确认同一文本永远得到同一向量——
// 否则存进去的向量和查询时算的向量对不上，检索直接失效。
func TestHashingEmbedderDeterministic(t *testing.T) {
	e := NewHashingEmbedder(128)
	a := embed(t, e, "go test 报 TestApplyDiscount 失败")
	b := embed(t, e, "go test 报 TestApplyDiscount 失败")

	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("第 %d 维不一致: %f vs %f", i, a[i], b[i])
		}
	}
}

// TestHashingEmbedderCaseAndSpaceInsensitive 确认大小写与空白不影响结果。
func TestHashingEmbedderCaseAndSpaceInsensitive(t *testing.T) {
	e := NewHashingEmbedder(128)
	a := embed(t, e, "Nil   Map   赋值")
	b := embed(t, e, "nil map 赋值")
	if score := Cosine(a, b); score < 0.999 {
		t.Fatalf("归一化后应完全一致，实际相似度 %.4f", score)
	}
}

// TestHashingEmbedderShortInput 确认空串与单字符不 panic、返回零向量。
func TestHashingEmbedderShortInput(t *testing.T) {
	e := NewHashingEmbedder(64)
	for _, s := range []string{"", " ", "a"} {
		v := embed(t, e, s)
		if len(v) != 64 {
			t.Fatalf("输入 %q 的向量维度不对: %d", s, len(v))
		}
		for _, x := range v {
			if x != 0 {
				t.Fatalf("输入 %q 应返回零向量", s)
			}
		}
	}
}

// TestHashingEmbedderThreshold 确认兜底实现的阈值在合理区间。
// 它属于 embedder 而不是全局配置：不同模型的分数分布完全不同。
func TestHashingEmbedderThreshold(t *testing.T) {
	if got := NewHashingEmbedder(512).DefaultThreshold(); got < 0.1 || got > 0.5 {
		t.Fatalf("哈希向量的推荐阈值应在 0.1~0.5，实际 %.2f", got)
	}
	if name := NewHashingEmbedder(512).Name(); name != "hashing-ngram" {
		t.Fatalf("Name() = %q", name)
	}
}

// TestTruncateKeepsValidUTF8 确认按字节截断不会切坏汉字。
func TestTruncateKeepsValidUTF8(t *testing.T) {
	s := strings.Repeat("折扣边界错误", 50) // 每个汉字 3 字节
	out := truncate(s, 100)

	if !strings.HasSuffix(out, "（已截断）") {
		t.Fatal("截断后应带标记")
	}
	if strings.Contains(out, "\ufffd") {
		t.Fatal("截断切坏了 UTF-8，出现了替换字符")
	}
	for _, r := range out {
		if r == '\uFFFD' {
			t.Fatal("截断切坏了 UTF-8")
		}
	}
}

// TestTruncateNoop 确认未超限时原样返回。
func TestTruncateNoop(t *testing.T) {
	if got := truncate("短文本", 100); got != "短文本" {
		t.Fatalf("未超限不该改动，实际 %q", got)
	}
}

// TestNoopStore 确认关闭案例库时行为可预期（召回永远为空，不报错）。
func TestNoopStore(t *testing.T) {
	var s Store = Noop{}
	if err := s.Add(nil, Case{ID: "x"}); err != nil { //nolint:staticcheck // 空实现不碰 ctx
		t.Fatalf("Add 不该报错: %v", err)
	}
	got, err := s.Recall(nil, "任意", 3) //nolint:staticcheck
	if err != nil || got != nil {
		t.Fatalf("Recall 应返回空且不报错，实际 %v %v", got, err)
	}
	if s.Mode() != "off" {
		t.Fatalf("Mode() = %q", s.Mode())
	}
}
