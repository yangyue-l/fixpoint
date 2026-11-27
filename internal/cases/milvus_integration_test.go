package cases

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

// 打真实 Milvus 的集成测试。未设置 MILVUS_ADDR 时自动跳过。
//
//   docker compose up -d etcd minio milvus
//   $env:MILVUS_ADDR="127.0.0.1:19530"
//   go test ./internal/cases/ -run Milvus -v

func newTestMilvus(t *testing.T) *Milvus {
	t.Helper()
	addr := os.Getenv("MILVUS_ADDR")
	if addr == "" {
		t.Skip("未设置 MILVUS_ADDR，跳过 Milvus 集成测试")
	}

	// 每次用独立集合：Milvus 的集合不会自己过期，
	// 复用固定集合名会让「上一次跑剩的案例」混进这次的召回结果，
	// 测试就变成依赖执行顺序的脆测试。
	coll := "codebug_cases_itest_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	m, err := NewMilvus(context.Background(), MilvusOptions{
		Addr:       addr,
		Collection: coll,
		Timeout:    20 * time.Second,
	}, NewHashingEmbedder(512))
	if err != nil {
		t.Fatalf("连接 Milvus 失败: %v", err)
	}
	t.Cleanup(func() {
		// 跑完删掉集合，不给 Milvus 留垃圾
		_ = m.post(context.Background(), "/v2/vectordb/collections/drop",
			map[string]any{"collectionName": coll}, nil)
		_ = m.Close()
	})
	return m
}

// TestMilvusRecall 覆盖「写入两条不相关案例，用近似问题召回」。
func TestMilvusRecall(t *testing.T) {
	m := newTestMilvus(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stamp := time.Now().Format("150405.000000")
	discount := Case{
		ID:        "itest-discount-" + stamp,
		Repo:      "D:/tmp-codebug-fixture",
		Problem:   "折扣边界错误：满 200 应减 30、满 500 应减 80，但临界值没享受折扣",
		Summary:   "把两个严格大于改成大于等于",
		Diff:      "-case total > 200:\n+case total >= 200:",
		Steps:     6,
		ElapsedMS: 21000,
		CreatedAt: time.Now().Unix(),
	}
	panicCase := Case{
		ID:        "itest-panic-" + stamp,
		Repo:      "D:/other",
		Problem:   "用户模块空指针 panic，nil map 赋值",
		Summary:   "加 nil 判断",
		Steps:     4,
		CreatedAt: time.Now().Unix(),
	}

	for _, c := range []Case{discount, panicCase} {
		if err := m.Add(ctx, c); err != nil {
			t.Fatalf("写入案例失败: %v", err)
		}
	}

	// 换个说法描述同一个 bug
	got, err := m.Recall(ctx, "折扣临界值判断写错，满 200 的订单没有减 30", 2)
	if err != nil {
		t.Fatalf("召回失败: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("一条案例都没召回")
	}
	if got[0].ID != discount.ID {
		t.Fatalf("最相似的应该是折扣案例，实际 %s（score=%.3f）", got[0].ID, got[0].Score)
	}
	if got[0].Summary == "" || got[0].Diff == "" {
		t.Fatalf("标量字段没取回来: %+v", got[0])
	}
	if got[0].Steps != discount.Steps || got[0].ElapsedMS != discount.ElapsedMS {
		t.Fatalf("数值字段没取回来: %+v", got[0])
	}
	t.Logf("召回 %d 条，首条 %s（score=%.3f，steps=%d）", len(got), got[0].ID, got[0].Score, got[0].Steps)
}

// TestMilvusRecallEmptyQuery 确认极端输入不会让检索崩掉。
func TestMilvusRecallEmptyQuery(t *testing.T) {
	m := newTestMilvus(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 空问题的向量是零向量，Milvus 仍应返回（可能是空结果），不能报错到上层
	got, err := m.Recall(ctx, "", 3)
	if err != nil {
		t.Fatalf("空查询不该报错: %v", err)
	}
	t.Logf("空查询返回 %d 条", len(got))
}

// TestMilvusAddRequiresID 确认没有 ID 的案例直接被拒，而不是写进一条无法引用的脏数据。
func TestMilvusAddRequiresID(t *testing.T) {
	m := newTestMilvus(t)
	if err := m.Add(context.Background(), Case{Problem: "x"}); err == nil {
		t.Fatal("缺少 ID 应该报错")
	}
}
