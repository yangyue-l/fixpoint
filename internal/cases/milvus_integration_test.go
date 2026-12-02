package cases

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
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
	return newTestMilvusWith(t, NewHashingEmbedder(512))
}

// newTestMilvusWith 用指定的 embedder 建一个独立集合，跑完删掉。
func newTestMilvusWith(t *testing.T, emb Embedder) *Milvus {
	t.Helper()
	addr := os.Getenv("MILVUS_ADDR")
	if addr == "" {
		t.Skip("未设置 MILVUS_ADDR，跳过 Milvus 集成测试")
	}

	// 每次用独立集合：Milvus 的集合不会自己过期，
	// 复用固定集合名会让「上一次跑剩的案例」混进这次的召回结果，
	// 测试就变成依赖执行顺序的脆测试。
	coll := "fixpoint_cases_itest_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	m, err := NewMilvus(context.Background(), MilvusOptions{
		Addr:       addr,
		Collection: coll,
		Timeout:    20 * time.Second,
	}, emb)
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

// TestMilvusRecallWithOllama 用本地真模型跑完整链路。
//
// 与上一个用例的区别在于「换说法」的幅度：这里查询文本与库里的问题
// 字面几乎不重合（「折扣」vs「满额减免」），哈希向量召不回来，语义向量可以。
// 这条用例就是「换真模型」这件事的验收标准。
func TestMilvusRecallWithOllama(t *testing.T) {
	if os.Getenv("OLLAMA_URL") == "" {
		t.Skip("未设置 OLLAMA_URL，跳过真模型召回测试")
	}
	emb := newTestOllama(t)
	m := newTestMilvusWith(t, emb)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	stamp := time.Now().Format("150405.000000")
	discount := Case{
		ID:        "itest-sem-discount-" + stamp,
		Problem:   "折扣边界错误：满 200 应减 30、满 500 应减 80，但临界值没享受折扣",
		Summary:   "把两个严格大于改成大于等于",
		Diff:      "-case total > 200:\n+case total >= 200:",
		Steps:     6,
		CreatedAt: time.Now().Unix(),
	}
	unrelated := Case{
		ID:        "itest-sem-k8s-" + stamp,
		Problem:   "Kubernetes pod 一直 Pending，节点资源不足无法调度",
		Summary:   "扩容节点池",
		CreatedAt: time.Now().Unix(),
	}
	for _, c := range []Case{discount, unrelated} {
		if err := m.Add(ctx, c); err != nil {
			t.Fatalf("写入案例失败: %v", err)
		}
	}

	// 字面几乎不重合，语义相同
	got, err := m.Recall(ctx, "买东西满额减免的规则少算钱了，判断条件写错了", 2)
	if err != nil {
		t.Fatalf("召回失败: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("一条案例都没召回")
	}
	if got[0].ID != discount.ID {
		t.Fatalf("语义召回应该命中折扣案例，实际 %s（score=%.3f）", got[0].ID, got[0].Score)
	}
	t.Logf("语义召回命中：%s（score=%.3f，阈值 %.2f）", got[0].ID, got[0].Score, emb.DefaultThreshold())
}

// TestMilvusDimMismatch 确认换了维度不同的 embedder 时，启动就给出可操作的报错，
// 而不是让每条写入都失败在 Milvus 深处。
func TestMilvusDimMismatch(t *testing.T) {
	addr := os.Getenv("MILVUS_ADDR")
	if addr == "" {
		t.Skip("未设置 MILVUS_ADDR，跳过 Milvus 集成测试")
	}
	ctx := context.Background()
	coll := "fixpoint_cases_dimtest_" + strconv.FormatInt(time.Now().UnixNano(), 36)

	// 先用 512 维建集合
	if _, err := NewMilvus(ctx, MilvusOptions{Addr: addr, Collection: coll}, NewHashingEmbedder(512)); err != nil {
		t.Fatalf("首次建集合失败: %v", err)
	}
	t.Cleanup(func() {
		_ = (&Milvus{baseURL: "http://" + addr, coll: coll, http: &http.Client{Timeout: 10 * time.Second}}).
			post(ctx, "/v2/vectordb/collections/drop", map[string]any{"collectionName": coll}, nil)
	})

	// 再用 256 维打开同名集合：必须报错，且错误信息说清怎么修
	_, err := NewMilvus(ctx, MilvusOptions{Addr: addr, Collection: coll}, NewHashingEmbedder(256))
	if err == nil {
		t.Fatal("维度不匹配时应该报错")
	}
	if !strings.Contains(err.Error(), "维度") {
		t.Fatalf("报错信息应说明维度问题，实际: %v", err)
	}
	t.Logf("维度校验生效: %v", err)
}

// TestMilvusAddRequiresID 确认没有 ID 的案例直接被拒，而不是写进一条无法引用的脏数据。
func TestMilvusAddRequiresID(t *testing.T) {
	m := newTestMilvus(t)
	if err := m.Add(context.Background(), Case{Problem: "x"}); err == nil {
		t.Fatal("缺少 ID 应该报错")
	}
	if _, err := m.Delete(context.Background(), ""); err == nil {
		t.Fatal("下架时缺少 ID 也应该报错")
	}
}

// TestMilvusDelete 覆盖下架：删掉之后不能再被召回，重复删要如实报 0。
//
// 这条不能只靠单测：Milvus 的删除是逻辑删除，deleteCount 会把「已删除的行」
// 再匹配一次——真机上表现为「删两次都返回 1」。第一次实测就是这么被打脸的，
// 所以现在先 query 确认存在再删。
func TestMilvusDelete(t *testing.T) {
	m := newTestMilvus(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	c := Case{
		ID:        "itest-del-" + time.Now().Format("150405.000000"),
		Repo:      "D:/tmp-codebug-fixture",
		Problem:   "折扣临界值判断错误，满 200 没有减 30",
		Summary:   "把 > 改成 >=",
		Diff:      "-case total > 200:\n+case total >= 200:",
		Steps:     6,
		ElapsedMS: 21000,
		CreatedAt: time.Now().Unix(),
	}
	if err := m.Add(ctx, c); err != nil {
		t.Fatalf("写入案例失败: %v", err)
	}

	n, err := m.Delete(ctx, c.ID)
	if err != nil {
		t.Fatalf("下架失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("第一次下架应报删除 1 条，实际 %d", n)
	}

	// 已经删过的再删一次：必须报 0，否则接口会假装成功
	n, err = m.Delete(ctx, c.ID)
	if err != nil {
		t.Fatalf("重复下架不该报错: %v", err)
	}
	if n != 0 {
		t.Fatalf("重复下架应报 0，实际 %d（说明 deleteCount 被当成了存在性判断）", n)
	}

	// 下架之后不能再被召回——这才是「下架」真正的语义
	got, err := m.Recall(ctx, c.Problem, 5)
	if err != nil {
		t.Fatalf("召回失败: %v", err)
	}
	for _, hit := range got {
		if hit.ID == c.ID {
			t.Fatalf("已下架的案例还在被召回: %s", hit.ID)
		}
	}
}

// TestMilvusDeleteBefore 覆盖保留期清理：早于截止时间的被删，晚于的留下。
func TestMilvusDeleteBefore(t *testing.T) {
	m := newTestMilvus(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	old := Case{
		ID: "itest-old-" + time.Now().Format("150405.000000"), Repo: "D:/x",
		Problem: "很久以前修过的边界问题", CreatedAt: time.Now().AddDate(0, 0, -120).Unix(),
	}
	fresh := Case{
		ID: "itest-fresh-" + time.Now().Format("150405.000000"), Repo: "D:/x",
		Problem: "刚修好的边界问题", CreatedAt: time.Now().Unix(),
	}
	for _, c := range []Case{old, fresh} {
		if err := m.Add(ctx, c); err != nil {
			t.Fatalf("写入案例 %s 失败: %v", c.ID, err)
		}
	}

	n, err := m.DeleteBefore(ctx, time.Now().AddDate(0, 0, -90))
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if n < 1 {
		t.Fatalf("应该清掉至少 1 条过期案例，实际 %d", n)
	}

	// 新案例必须还在
	got, err := m.Recall(ctx, fresh.Problem, 5)
	if err != nil {
		t.Fatalf("召回失败: %v", err)
	}
	var foundFresh, foundOld bool
	for _, hit := range got {
		if hit.ID == fresh.ID {
			foundFresh = true
		}
		if hit.ID == old.ID {
			foundOld = true
		}
	}
	if !foundFresh {
		t.Fatal("保留期内的案例被误删了")
	}
	if foundOld {
		t.Fatal("过期案例没有被清理")
	}
}

// TestMilvusTrim 覆盖条数上限：超出时删最旧的，最新的必须留下。
//
// 断言重点是「删对了对象」而不是「删够了数量」：删错方向的后果是
// 悄悄把最有参考价值的新案例清掉，而日志上看起来一切正常。
func TestMilvusTrim(t *testing.T) {
	m := newTestMilvus(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	base := time.Now().Unix()
	ids := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		id := "itest-trim-" + strconv.Itoa(i) + "-" + time.Now().Format("150405.000000")
		ids = append(ids, id)
		if err := m.Add(ctx, Case{
			ID:        id,
			Repo:      "D:/x",
			Problem:   "第 " + strconv.Itoa(i) + " 个问题",
			Summary:   "结论",
			CreatedAt: base + int64(i),
		}); err != nil {
			t.Fatalf("写入第 %d 条失败: %v", i, err)
		}
	}

	n, err := m.Trim(ctx, 2)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if n != 4 {
		t.Fatalf("6 条压到 2 条应删 4 条，实际 %d", n)
	}

	// 留下的应该是最新的两条。用 query 直接看集合里还剩哪些 id，
	// 不走召回——召回有相似度排序，不适合做集合成员断言。
	remain := queryIDs(t, m, ctx)
	for _, id := range ids[:4] {
		if remain[id] {
			t.Fatalf("最旧的案例 %s 应该被删掉", id)
		}
	}
	for _, id := range ids[4:] {
		if !remain[id] {
			t.Fatalf("最新的案例 %s 不该被删", id)
		}
	}

	// 上限比实际条数大时不该删东西
	if n, err := m.Trim(ctx, 100); err != nil || n != 0 {
		t.Fatalf("未超上限时不该删除，实际 n=%d err=%v", n, err)
	}
	// 0 表示不限，同样不该动
	if n, err := m.Trim(ctx, 0); err != nil || n != 0 {
		t.Fatalf("上限为 0 时不该删除，实际 n=%d err=%v", n, err)
	}
}

// queryIDs 返回集合里剩下的 id 集合，供清理类测试断言。
func queryIDs(t *testing.T, m *Milvus, ctx context.Context) map[string]bool {
	t.Helper()
	payload := map[string]any{
		"collectionName":   m.coll,
		"filter":           `id != ""`,
		"outputFields":     []string{"id"},
		"limit":            100,
		"consistencyLevel": "Strong",
	}
	var rows []map[string]any
	if err := m.post(ctx, "/v2/vectordb/entities/query", payload, &rows); err != nil {
		t.Fatalf("查询集合内容失败: %v", err)
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		if id, ok := r["id"].(string); ok {
			out[id] = true
		}
	}
	return out
}
