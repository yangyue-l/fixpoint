package cases

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/liu/fixpoint/internal/textutil"
)

// Milvus 用 Milvus 存案例向量，按内积（向量已归一化，等价余弦）召回。
//
// 为什么不引官方 gRPC SDK：Milvus 2.4+ 的 proxy 同时提供 RESTful 接口，
// 这套需求（建集合 / 插入 / 检索）用 HTTP + JSON 就够了。
// 少引 SDK 意味着少几十个传递依赖（grpc、protobuf、gogo…），
// 编译更快、升级面更小——这个项目的依赖面已经够大了。
//
// 集合结构刻意扁平：一条案例一行，标量字段 + 一个向量。
// 不拆「案例 → 多个代码片段」，因为召回单位就是「一次修复」。
type Milvus struct {
	baseURL string // 形如 http://127.0.0.1:19530
	coll    string
	dim     int
	emb     Embedder
	http    *http.Client
}

// MilvusOptions 是构造参数。
type MilvusOptions struct {
	Addr       string // 形如 127.0.0.1:19530，多个用逗号分隔（取第一个）
	Collection string
	Timeout    time.Duration
}

// outputFields 是召回时一并返回的标量字段。
var outputFields = []string{"repo", "problem", "summary", "diff", "steps", "elapsed_ms", "created_at"}

// vectorField 是向量列名，建集合、写入、检索、维度校验都靠它对齐。
const vectorField = "vector"

// NewMilvus 连接 Milvus 并确保集合与索引就绪。
func NewMilvus(ctx context.Context, opt MilvusOptions, emb Embedder) (*Milvus, error) {
	if opt.Addr == "" {
		return nil, errors.New("Milvus 地址为空")
	}
	if opt.Collection == "" {
		opt.Collection = "fixpoint_cases"
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 10 * time.Second
	}

	addr := strings.TrimSpace(strings.Split(opt.Addr, ",")[0])
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}

	m := &Milvus{
		baseURL: strings.TrimRight(addr, "/"),
		coll:    opt.Collection,
		dim:     emb.Dim(),
		emb:     emb,
		http:    &http.Client{Timeout: opt.Timeout},
	}
	if err := m.ensure(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// Mode 实现 Store。
func (m *Milvus) Mode() string { return "milvus" }

// Close 实现 Store。REST 实现没有长连接，无事可做。
func (m *Milvus) Close() error { return nil }

// ensure 建集合、建索引、加载。三步都幂等：
// 多实例同时启动时谁先跑谁建，后来者复用（重复创建的报错直接忽略）。
func (m *Milvus) ensure(ctx context.Context) error {
	var has struct {
		Has bool `json:"has"`
	}
	if err := m.post(ctx, "/v2/vectordb/collections/has",
		map[string]any{"collectionName": m.coll}, &has); err != nil {
		return fmt.Errorf("检查集合 %s 失败: %w", m.coll, err)
	}

	if !has.Has {
		payload := map[string]any{
			"collectionName": m.coll,
			"schema": map[string]any{
				"autoId":             false,
				"enableDynamicField": false,
				"fields":             m.fields(),
			},
			// HNSW 而不是 IVF：案例库量级小，IVF 的聚类在样本少时召回很差
			"indexParams": []map[string]any{{
				"fieldName":  "vector",
				"indexName":  "vector_idx",
				"metricType": "IP",
				"indexType":  "HNSW",
				"params":     map[string]string{"M": "16", "efConstruction": "200"},
			}},
		}
		if err := m.post(ctx, "/v2/vectordb/collections/create", payload, nil); err != nil {
			if !isAlreadyExists(err) {
				return fmt.Errorf("创建集合 %s 失败: %w", m.coll, err)
			}
		}
	}

	// 加载幂等，每次启动都调，省得处理「已加载 / 未加载」两种状态
	if err := m.post(ctx, "/v2/vectordb/collections/load",
		map[string]any{"collectionName": m.coll}, nil); err != nil {
		return fmt.Errorf("加载集合 %s 失败: %w", m.coll, err)
	}

	// 维度校验放在最后：换 embedder 后旧集合的向量不能复用，
	// 不校验的话写入会失败在 Milvus 深处，报错信息完全看不出是「维度不匹配」。
	return m.checkDim(ctx)
}

// checkDim 校验已有集合的向量维度与当前 embedder 一致。
//
// 换 embedder（比如从哈希向量换成本地 bge-m3）时维度会变（512 → 1024），
// 旧集合必须删掉或换名，否则每一条写入都会失败。
// 这里在启动时就把它拦下来，并给出可操作的提示。
func (m *Milvus) checkDim(ctx context.Context) error {
	var info struct {
		Fields []struct {
			Name   string `json:"name"`
			Params []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"params"`
		} `json:"fields"`
	}
	if err := m.post(ctx, "/v2/vectordb/collections/describe",
		map[string]any{"collectionName": m.coll}, &info); err != nil {
		return fmt.Errorf("读取集合 %s 结构失败: %w", m.coll, err)
	}

	for _, f := range info.Fields {
		if f.Name != vectorField {
			continue
		}
		for _, p := range f.Params {
			if p.Key != "dim" {
				continue
			}
			got, err := strconv.Atoi(p.Value)
			if err != nil {
				continue
			}
			if got != m.dim {
				return fmt.Errorf(
					"集合 %s 的向量维度是 %d，当前 embedder（%s）是 %d 维：换 embedder 后旧向量不能复用，"+
						"请删除该集合或改用其它 CASE_COLLECTION",
					m.coll, got, m.emb.Name(), m.dim)
			}
		}
	}
	return nil
}

// fields 描述集合结构。max_length 是字节上限，中文一个字 3 字节，
// 所以 8192 大约能放 2700 个汉字，对案例摘要足够。
func (m *Milvus) fields() []map[string]any {
	str := func(name string, maxLen string) map[string]any {
		return map[string]any{
			"fieldName":         name,
			"dataType":          "VarChar",
			"elementTypeParams": map[string]string{"max_length": maxLen},
		}
	}
	num := func(name string) map[string]any {
		return map[string]any{"fieldName": name, "dataType": "Int64"}
	}

	primary := str("id", "64")
	primary["isPrimary"] = true

	return []map[string]any{
		primary,
		str("repo", "512"),
		str("problem", "8192"),
		str("summary", "8192"),
		str("diff", "16384"),
		num("steps"),
		num("elapsed_ms"),
		num("created_at"),
		{
			"fieldName":         "vector",
			"dataType":          "FloatVector",
			"elementTypeParams": map[string]string{"dim": fmt.Sprint(m.dim)},
		},
	}
}

// Add 实现 Store。
func (m *Milvus) Add(ctx context.Context, c Case) error {
	if c.ID == "" {
		return errors.New("案例缺少 ID")
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = time.Now().Unix()
	}

	vec, err := m.emb.Embed(ctx, c.Problem)
	if err != nil {
		return fmt.Errorf("计算案例向量失败: %w", err)
	}

	row := map[string]any{
		"id":         truncate(c.ID, 60),
		"repo":       truncate(c.Repo, maxRepo),
		"problem":    truncate(c.Problem, maxProblem),
		"summary":    truncate(c.Summary, maxSummary),
		"diff":       truncate(c.Diff, maxDiff),
		"steps":      c.Steps,
		"elapsed_ms": c.ElapsedMS,
		"created_at": c.CreatedAt,
		"vector":     vec,
	}
	payload := map[string]any{"collectionName": m.coll, "data": []map[string]any{row}}
	if err := m.post(ctx, "/v2/vectordb/entities/insert", payload, nil); err != nil {
		return fmt.Errorf("写入案例失败: %w", err)
	}
	return nil
}

// Recall 实现 Store。
//
// 查询用 Strong 一致性：案例刚写完就要能被下一次召回读到。
// 默认的 Bounded 可能让「刚修好的那条」查不到，看起来像没生效。
func (m *Milvus) Recall(ctx context.Context, problem string, topK int) ([]Case, error) {
	if topK <= 0 {
		topK = 3
	}

	vec, err := m.emb.Embed(ctx, problem)
	if err != nil {
		return nil, fmt.Errorf("计算查询向量失败: %w", err)
	}

	payload := map[string]any{
		"collectionName": m.coll,
		"data":           [][]float32{vec},
		"annsField":      "vector",
		"limit":          topK,
		"outputFields":   outputFields,
		"searchParams": map[string]any{
			"metricType": "IP",
			"params":     map[string]string{"ef": "64"},
		},
		"consistencyLevel": "Strong",
	}

	var hits []map[string]any
	if err := m.post(ctx, "/v2/vectordb/entities/search", payload, &hits); err != nil {
		return nil, fmt.Errorf("召回案例失败: %w", err)
	}
	return parseHits(hits), nil
}

// parseHits 把 REST 返回的命中解析成 Case。
//
// 字段可能平铺在命中项上，也可能包在 entity 子对象里（不同小版本有差异），
// 两种都兼容——这类差异不值得让上层知道。
func parseHits(hits []map[string]any) []Case {
	out := make([]Case, 0, len(hits))
	for _, h := range hits {
		fields := h
		if entity, ok := h["entity"].(map[string]any); ok && len(entity) > 0 {
			fields = entity
		}
		c := Case{}
		if id, ok := h["id"].(string); ok {
			c.ID = id
		} else if id, ok := fields["id"].(string); ok {
			c.ID = id
		}
		if d, ok := h["distance"].(float64); ok {
			c.Score = float32(d)
		}
		c.Repo, _ = fields["repo"].(string)
		c.Problem, _ = fields["problem"].(string)
		c.Summary, _ = fields["summary"].(string)
		c.Diff, _ = fields["diff"].(string)
		if v, ok := fields["steps"].(float64); ok {
			c.Steps = int(v)
		}
		if v, ok := fields["elapsed_ms"].(float64); ok {
			c.ElapsedMS = int64(v)
		}
		if v, ok := fields["created_at"].(float64); ok {
			c.CreatedAt = int64(v)
		}
		out = append(out, c)
	}
	return out
}

// Delete 实现 Store：先确认存在，再删。
//
// 为什么要多查一次：Milvus 的 deleteCount 是「匹配到的行数」，而删除是逻辑删除
// ——同一批行还会被再次匹配，删第二次照样返回 1。拿它当「是否存在」用，
// 就会把「已经下架过」误报成「删除成功」，让人以为还有一条在污染召回。
func (m *Milvus) Delete(ctx context.Context, id string) (int64, error) {
	if strings.TrimSpace(id) == "" {
		return 0, errors.New("缺少案例 ID")
	}
	// 用 %q 拼 filter：ID 来自 URL 路径，直接字符串拼接会被注入成任意表达式
	filter := fmt.Sprintf("id in [%q]", id)

	ok, err := m.exists(ctx, filter)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}

	n, err := m.deleteByFilter(ctx, filter)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		n = 1 // 计数不可靠，但刚才已经确认它存在，如实报 1
	}
	return n, nil
}

// exists 用 query 判断 filter 是否还能匹配到行。
//
// Strong 一致性是必需的：默认的 Bounded 可能让「刚删掉的那条」还查得到，
// 于是第二次下架又会报成功。
func (m *Milvus) exists(ctx context.Context, filter string) (bool, error) {
	payload := map[string]any{
		"collectionName":   m.coll,
		"filter":           filter,
		"outputFields":     []string{"id"},
		"limit":            1,
		"consistencyLevel": "Strong",
	}
	var rows []map[string]any
	if err := m.post(ctx, "/v2/vectordb/entities/query", payload, &rows); err != nil {
		return false, fmt.Errorf("查询案例失败: %w", err)
	}
	return len(rows) > 0, nil
}

// DeleteBefore 实现 Store：清理早于 cutoff 的案例。
func (m *Milvus) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return m.deleteByFilter(ctx, fmt.Sprintf("created_at < %d", cutoff.Unix()))
}

// trimScanLimit 是一次最多扫描多少条案例。Milvus 的 query 有默认上限，
// 显式写出来比依赖默认值可靠；真堆到这个量级，说明该换存储而不是加内存。
const trimScanLimit = 16384

// trimBatchSize 是每批删除的条数。filter 里塞几万个 id 会超长，
// 而且一批失败时小批次更容易重试成功。
const trimBatchSize = 200

// Trim 实现 Store：把总数压到 max 以内，删最旧的。
//
// 实现上的三个选择：
//  1. 一次把 id + created_at 全查回来在本地排序，不用 order by——
//     Milvus 的 query 对排序支持有限，按标量排全量再取最旧的反而更稳。
//  2. 返回值用「提交删除的条数」，不用 deleteCount。后者是逻辑删除匹配到的
//     行数，重复匹配同一批行照样返回数字（这个坑下架案例时已经踩过一次）。
//  3. 先查再删，不做「超过就直接删」的估算——删多了没法恢复。
func (m *Milvus) Trim(ctx context.Context, max int) (int64, error) {
	if max <= 0 {
		return 0, nil
	}

	payload := map[string]any{
		"collectionName":   m.coll,
		"filter":           `id != ""`,
		"outputFields":     []string{"id", "created_at"},
		"limit":            trimScanLimit,
		"consistencyLevel": "Strong",
	}
	var rows []map[string]any
	if err := m.post(ctx, "/v2/vectordb/entities/query", payload, &rows); err != nil {
		return 0, fmt.Errorf("查询案例总量失败: %w", err)
	}
	if len(rows) <= max {
		return 0, nil
	}

	type ref struct {
		id string
		at int64
	}
	refs := make([]ref, 0, len(rows))
	for _, r := range rows {
		id, _ := r["id"].(string)
		if id == "" {
			continue
		}
		at, _ := r["created_at"].(float64)
		refs = append(refs, ref{id: id, at: int64(at)})
	}
	if len(refs) <= max {
		return 0, nil
	}

	// 最旧的排前面：时间相同（同一秒写入的）按 id 兜底，保证顺序稳定，
	// 否则每次清理删掉的是不同的行，排查时会以为数据在乱跳。
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].at == refs[j].at {
			return refs[i].id < refs[j].id
		}
		return refs[i].at < refs[j].at
	})

	var removed int64
	drop := refs[:len(refs)-max]
	for start := 0; start < len(drop); start += trimBatchSize {
		end := min(start+trimBatchSize, len(drop))
		batch := drop[start:end]

		ids := make([]string, 0, len(batch))
		for _, r := range batch {
			// %q 而不是裸拼：id 可能含引号，直接拼会变成任意表达式
			ids = append(ids, strconv.Quote(r.id))
		}
		if _, err := m.deleteByFilter(ctx, "id in ["+strings.Join(ids, ",")+"]"); err != nil {
			// 已经删掉的批次不撤回，把已删条数一起报出去——
			// 只返回 0 会让日志显示「清理成功但没删东西」，
			// 而实际上库里已经少了一批，下次又按同样的判断再删一遍。
			return removed, fmt.Errorf("清理旧案例失败（已删 %d 条）: %w", removed, err)
		}
		removed += int64(len(batch))
	}
	return removed, nil
}

// deleteByFilter 是删除的公共实现。
func (m *Milvus) deleteByFilter(ctx context.Context, filter string) (int64, error) {
	payload := map[string]any{"collectionName": m.coll, "filter": filter}
	var data struct {
		DeleteCount int64 `json:"deleteCount"`
	}
	if err := m.post(ctx, "/v2/vectordb/entities/delete", payload, &data); err != nil {
		return 0, fmt.Errorf("删除案例失败: %w", err)
	}
	return data.DeleteCount, nil
}

// post 调用 Milvus REST 接口，把 data 解到 out。
func (m *Milvus) post(ctx context.Context, path string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("序列化请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.http.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s 失败: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(string(raw), 300))
	}

	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("解析响应失败: %w (%s)", err, clip(string(raw), 200))
	}
	if env.Code != 0 {
		return fmt.Errorf("Milvus 返回错误 code=%d: %s", env.Code, env.Message)
	}
	if out == nil || len(env.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("解析 data 失败: %w", err)
	}
	return nil
}

// isAlreadyExists 判断错误是否为「集合已存在」——并发启动时另一个实例抢先建了。
func isAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exist") || strings.Contains(msg, "code=65535")
}

// clip 截断错误信息，避免把整个响应体塞进日志。
// 按字节限长但不切断 UTF-8 字符，否则日志里会出现乱码。
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return textutil.Cut(s, max) + "..."
}
