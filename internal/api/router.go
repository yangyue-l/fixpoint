// Package api 暴露 HTTP 接口：提交任务、查询状态、SSE 流式看执行过程。
//
// 这一层只管 HTTP，不含任何执行逻辑：提交任务 = 落库 + 投递队列，
// 真正的执行在 internal/runner 里，由队列驱动。
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/liu/fixpoint/internal/auth"
	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/obs"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/ratelimit"
	"github.com/liu/fixpoint/internal/store"
	"github.com/liu/fixpoint/internal/workspace"
)

// newID 生成任务 ID。
func newID() string { return uuid.NewString() }

// Deps 是 API 层的外部依赖。用结构体而不是长参数列表：
// 每加一个中间件只改这里，不动每个调用点。
type Deps struct {
	Store  store.Store
	Bus    broker.Bus   // 为空则退化为进程内事件总线
	Locker coord.Locker // 为空则退化为进程内锁
	Queue  queue.Queue  // 为空则退化为进程内队列

	Keys    *auth.Set         // 为空表示不启用鉴权
	Limiter ratelimit.Limiter // 为空则退化为进程内限流
	// Cancel 是跨实例的取消信号。为空则退化为进程内实现。
	Cancel coord.Signal
	// Cases 是案例库，只用于下架接口；为空则退化为空实现（下架直接拒绝）。
	Cases cases.Store
	// Metrics 是与 worker 共用的指标注册表；为空则自建一个。
	Metrics *obs.Registry
	// CaseMode 是历史案例库的实现名（off / milvus），仅用于 /healthz 展示。
	CaseMode string
}

// Server 聚合 API 所需的全部依赖。
type Server struct {
	store    store.Store
	bus      broker.Bus
	locker   coord.Locker
	queue    queue.Queue
	keys     *auth.Set
	limiter  ratelimit.Limiter
	cancel   coord.Signal
	caseMode string
	worker   bool
	cfg      config.Config
	metrics  *httpMetrics
	cases    cases.Store
}

// New 构造 API 服务。
//
// 注意这里已经没有并发闸门了：一期是 `chan struct{}` 信号量，
// 现在并发由队列的 prefetch 控制——信号量只能约束单进程，prefetch 能随实例数放大。
//
// 也不持有 agent.Engine：API 层一行执行代码都不该有。
// 最后一项同步执行（/verify）改成投递任务之后，这里彻底不需要引擎了。
func New(cfg config.Config, d Deps) *Server {
	if d.Bus == nil {
		d.Bus = broker.NewLocal()
	}
	if d.Locker == nil {
		d.Locker = coord.NewLocalLocker()
	}
	if d.Queue == nil {
		d.Queue = queue.NewLocal(cfg.MaxWorkers, 0)
	}
	if d.Limiter == nil {
		d.Limiter = ratelimit.NewLocal()
	}
	if d.Keys == nil {
		d.Keys = auth.New(nil)
	}
	if d.Cancel == nil {
		d.Cancel = coord.NewLocalSignal()
	}
	if d.Cases == nil {
		d.Cases = cases.Noop{}
	}
	if d.CaseMode == "" {
		d.CaseMode = "off"
	}
	return &Server{
		store:    d.Store,
		bus:      d.Bus,
		locker:   d.Locker,
		queue:    d.Queue,
		keys:     d.Keys,
		limiter:  d.Limiter,
		cancel:   d.Cancel,
		caseMode: d.CaseMode,
		worker:   cfg.Worker,
		cfg:      cfg,
		metrics:  newHTTPMetrics(d.Metrics),
		cases:    d.Cases,
	}
}

// Router 注册全部路由。
func (s *Server) Router() *gin.Engine {
	// 默认 release 模式：debug 模式会把整张路由表打到 **stdout**，
	// 既污染日志采集（我们只收 stderr），也把内部路径暴露给能看到进程输出的人。
	// 显式设了 GIN_MODE、或测试里设了 TestMode 时不干预。
	if gin.Mode() == gin.DebugMode && os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()
	// 顺序：先兜 panic → 发请求 ID → 接上追踪链路 → 记录访问日志。
	// 记录放最后是因为它要读到前面两步塞进 context 的标识。
	r.Use(gin.Recovery(), s.requestIDMiddleware(), s.traceMiddleware(), s.accessLogMiddleware())

	// /healthz 直接暴露运行模式：多实例联调时一眼看出哪个实例连了中间件、
	// 哪个还在跑进程内实现（后者说明配置漏了，跨实例必然出问题）。
	// 它不需要鉴权：探针（k8s / 负载均衡）拿不到密钥，探不通就等于全下线。
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":    "ok",
			"model":     s.cfg.Model,
			"instance":  s.cfg.InstanceID,
			"bus":       s.bus.Mode(),
			"lock":      s.locker.Mode(),
			"queue":     s.queue.Mode(),
			"ratelimit": s.limiter.Mode(),
			"cancel":    s.cancel.Mode(),
			"auth":      s.keys.Len() > 0,
			"cases":     s.caseMode,
			"worker":    s.worker,
			// 并发配额，0 表示不限
			"max_inflight": s.cfg.MaxInflightPerCaller,
		})
	})

	// /metrics 与 /healthz 同样免鉴权：Prometheus 抓取端拿不到业务密钥。
	// 暴露的只有计数、耗时和实例标识，不含 problem / diff 这些任务内容。
	r.GET("/metrics", s.exposeMetrics)

	v1 := r.Group("/api/v1")
	// 顺序不能换：先鉴权再限流，否则未认证请求也能消耗配额
	v1.Use(s.authMiddleware(), s.rateLimitMiddleware())
	{
		v1.POST("/tasks", s.createTask)
		v1.GET("/tasks", s.listTasks)
		v1.GET("/tasks/:id", s.getTask)
		v1.GET("/tasks/:id/steps", s.listSteps)
		v1.GET("/tasks/:id/events", s.streamEvents)
		// 补丁的两种交付方式：下载走 GET（可直接 curl），回收走 POST（有副作用）
		v1.GET("/tasks/:id/patch", s.downloadPatch)
		v1.POST("/tasks/:id/apply", s.applyPatch)
		v1.POST("/tasks/:id/retry", s.retryTask)
		v1.POST("/tasks/:id/cancel", s.cancelTask)
		v1.POST("/verify", s.verifyRepo)
		v1.DELETE("/cases/:id", s.deleteCase)
		v1.GET("/stats", s.stats)
	}
	return r
}

// exposeMetrics 暴露 Prometheus 文本格式的指标。
//
// 任务指标每次抓取都查一次库：这是有意的取舍——本进程不维护「任务总数」这类
// 跨实例状态（维护了也会因为多实例各算一份而失真）。抓取频率通常是 15s 一次，
// 两条 COUNT 查询的代价远低于引入一套指标聚合。
func (s *Server) exposeMetrics(c *gin.Context) {
	var b strings.Builder
	s.metrics.reg.Export(&b)

	if st, err := s.store.Stats(c.Request.Context()); err == nil {
		obs.WriteTaskStats(&b, st.Succeeded, st.Failed, st.Inflight)
	} else {
		// 库挂了也要输出 HTTP 指标：抓取端拿到半份数据，比拿到 500 有用得多
		log.Printf("采集任务指标失败（本次只输出 HTTP 指标）: %v", err)
	}

	obs.WriteInstanceInfo(&b, []string{
		"instance", s.cfg.InstanceID,
		"model", s.cfg.Model,
		"worker", strconv.FormatBool(s.cfg.Worker),
		"bus", s.bus.Mode(),
		"lock", s.locker.Mode(),
		"queue", s.queue.Mode(),
		"cancel", s.cancel.Mode(),
		"cases", s.caseMode,
	})

	c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	c.String(http.StatusOK, b.String())
}

type createTaskReq struct {
	Repo          string `json:"repo" binding:"required"`
	Problem       string `json:"problem" binding:"required"`
	MaxIterations int    `json:"max_iterations"`
	AllowTestEdit bool   `json:"allow_test_edit"`
}

// createTask 落库后把任务投递到队列，立刻返回 202。
//
// 为什么不同步执行：agent 动辄运行一分钟，同步等会把网关和客户端都拖死。
// 为什么用队列而不是直接起协程：协程随进程消失，队列不会——
// 进程重启后未 ack 的消息会被重投给别的实例。
func (s *Server) createTask(c *gin.Context) {
	var req createTaskReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	caller := ""
	if key, ok := identityFrom(c); ok {
		caller = key.Name
	}

	// 按调用方的并发上限：数的是「还没跑完的任务」，不是请求速率。
	// 这两者是不同的约束——限流管住入口速度，这里管住同时在跑的量。
	task := &store.Task{
		ID:       newID(),
		RepoPath: req.Repo,
		Problem:  req.Problem,
		Kind:     store.TaskKindFix,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
		Caller:   caller,
	}
	s.submitWithQuota(c, caller, task, queue.Job{
		TaskID:        task.ID,
		Repo:          req.Repo,
		Problem:       req.Problem,
		MaxIterations: req.MaxIterations,
		AllowTestEdit: req.AllowTestEdit,
		// 把当前请求的链路带给 worker：否则「这次慢是慢在 API 还是 worker」
		// 只能靠时间戳猜。队列消息里带的是标准 traceparent，跨语言也能接。
		TraceParent: traceParentFrom(c),
	})
}

// traceParentFrom 取出当前请求的 traceparent，供下游（队列 / worker）继续传播。
func traceParentFrom(c *gin.Context) string {
	if ids, ok := obs.FromContext(c.Request.Context()); ok {
		return obs.Format(ids)
	}
	return ""
}

// submit 是「提交类接口」的公共骨架：落库 → 投递 → 202。
func (s *Server) submit(c *gin.Context, task *store.Task, job queue.Job) {
	if err := s.store.CreateTask(c.Request.Context(), task); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := s.queue.Publish(c.Request.Context(), job); err != nil {
		// 投递失败必须把任务落成失败，否则它会永远停在 pending，
		// 前端只能看到一个不动的进度条。
		task.Status = store.StatusFailed
		task.Error = "任务投递失败: " + err.Error()
		if upErr := s.store.UpdateTask(c.Request.Context(), task); upErr != nil {
			// 连失败状态都写不进去时，任务会停在 pending；至少把原因留在日志里。
			log.Printf("任务 %s 投递失败且状态落库失败（会停在 pending）: %v", task.ID, upErr)
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": task.Error, "id": task.ID})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"id":     task.ID,
		"kind":   task.KindOrFix(),
		"status": task.Status,
		"events": fmt.Sprintf("/api/v1/tasks/%s/events", task.ID),
	})
}

// submitWithQuota 在并发配额内完成「查计数 → 落库 → 投递」。
//
// 锁必须包住落库，不能只包住查计数：只查不建的话，锁一放两个并发请求
// 就会读到同一个 limit-1，双双通过——锁白加了，配额形同虚设。
//
// 锁拿不到、或计数查询失败时放行并告警：和限流器一样的取舍，可用性优先。
// 代价是故障期间配额可能被短暂超出，这一点如实留在日志里。
func (s *Server) submitWithQuota(c *gin.Context, caller string, task *store.Task, job queue.Job) {
	if caller == "" || s.cfg.MaxInflightPerCaller <= 0 {
		s.submit(c, task, job)
		return
	}

	ctx := c.Request.Context()
	limit := s.cfg.MaxInflightPerCaller

	h, err := s.locker.AcquireWait(ctx, "admit:"+caller, 5*time.Second, 2*time.Second)
	if err != nil {
		log.Printf("并发配额检查拿不到锁，本次放行: %v", err)
		s.submit(c, task, job)
		return
	}
	defer func() { _ = h.Release(context.Background()) }()

	n, err := s.store.CountInflight(ctx, caller)
	if err != nil {
		log.Printf("统计在跑任务数失败，本次放行: %v", err)
		s.submit(c, task, job)
		return
	}
	if n >= limit {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":          "该调用方在跑的任务数已达上限",
			"inflight":       n,
			"max":            limit,
			"retry_after_ms": 5000,
		})
		return
	}

	s.submit(c, task, job)
}

func (s *Server) getTask(c *gin.Context) {
	task, err := s.store.GetTask(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	c.JSON(http.StatusOK, task)
}

// cancelTask 取消一个任务。
//
// 两件事必须都做，缺一不可：
//   - 改库：拦住还在队列里排队的任务（worker 取到时会看到终态直接跳过）
//   - 发信号：叫停正在跑的实例。它此刻可能正在改文件、跑 go test，
//     光改库它根本看不见
//
// 顺序是「先改库再发信号」：反过来的话，跑任务那边收到信号时查库可能还是
// running，于是把自己的状态写回去，取消就白点了。
func (s *Server) cancelTask(c *gin.Context) {
	id := c.Param("id")
	ctx := c.Request.Context()

	task, err := s.store.GetTask(ctx, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}

	switch task.Status {
	case store.StatusCanceled:
		// 幂等：用户手抖点两次、客户端重试，都不该报错
		c.JSON(http.StatusOK, gin.H{"id": id, "status": task.Status})
		return
	case store.StatusSucceeded, store.StatusFailed:
		c.JSON(http.StatusConflict, gin.H{
			"error":  "任务已结束，无法取消",
			"id":     id,
			"status": task.Status,
		})
		return
	}

	task.Status = store.StatusCanceled
	task.Error = "调用方取消"
	if err := s.store.UpdateTask(ctx, task); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 信号发不出去不回滚状态：库里已是终态，任务再被取到也不会跑；
	// 只有「正在跑的那个」可能还在烧，所以这里如实记录而不是假装成功。
	if err := s.cancel.Request(ctx, id); err != nil {
		log.Printf("任务 %s 已标记取消，但取消信号发送失败（在跑的实例可能继续执行）: %v", id, err)
	}

	// 让已经连上的 SSE 立刻收尾，不必等到下一次状态回查
	_ = s.bus.Finish(ctx, id)

	log.Printf("任务 %s 被调用方取消", id)
	c.JSON(http.StatusOK, gin.H{"id": id, "status": task.Status})
}

type retryReq struct {
	// Hint 是用户看完上次失败后的补充说明。它会拼进新任务的问题描述，
	// 因此也一并落库、一并进下一轮的 prompt。
	Hint string `json:"hint"`
}

// retryTask 用同一份问题描述再跑一次，接上一次失败留下的工作区。
//
// 为什么不把原任务重置回 pending：
//  1. 原任务的轮数、耗时、token、结论都要保留——「第几次才修好」是判断
//     提示词好坏的唯一依据，覆盖写会让它彻底消失；
//  2. 重置要求状态机允许 failed → pending，而那个反向迁移会被所有
//     「终态不可变」的假设推翻（幂等检查、取消幂等、SSE 收尾都依赖它）。
//
// 所以这里新建一条任务，用 retry_of 指向这条修复链的第一次尝试：
// 整条链共用一个工作区，失败现场接得上，统计也能按链聚合。
func (s *Server) retryTask(c *gin.Context) {
	ctx := c.Request.Context()
	src, err := s.store.GetTask(ctx, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	if src.KindOrFix() != store.TaskKindFix {
		c.JSON(http.StatusConflict, gin.H{
			"error": "只有修复任务可以续跑",
			"kind":  src.KindOrFix(),
		})
		return
	}
	// 只有失败的任务值得续跑：succeeded 已有结论，还在跑的轮不到，
	// canceled 是用户主动放弃的决定——替他「续上」等于不尊重那个决定。
	if src.Status != store.StatusFailed {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "只有失败的任务可以续跑",
			"status": src.Status,
		})
		return
	}

	var req retryReq
	// body 可以省略；但写了就必须是合法 JSON，否则静默忽略会让人以为
	// 补充说明生效了，下一轮却看不到它。
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体不是合法 JSON"})
		return
	}

	problem := src.Problem
	if h := strings.TrimSpace(req.Hint); h != "" {
		problem += "\n\n## 补充说明\n" + h
	}

	// 链的第一次尝试才是工作区的命名依据；在第一次尝试上重试就指向自己。
	root := src.RetryOf
	if root == "" {
		root = src.ID
	}

	// 幂等：同一条链同时只允许一个尝试在跑。
	//
	// 连点两次、客户端重试，会各建一条任务、各花一份 token，而它们读的是
	// 同一个工作区——后一份几乎必然是在前一份没跑完的中间状态上动手。
	// 「查 + 建」必须包在同一把锁里，否则两个并发请求会同时读到「没有在跑的」，
	// 双双通过，和并发配额那次是同一类错误。
	unlock := s.lockRetryChain(ctx, root)
	defer unlock()

	if n, err := s.store.CountActiveRetries(ctx, root); err != nil {
		// 查不到就放行：和并发配额一样的取舍，可用性优先。
		log.Printf("统计修复链在跑任务数失败，本次放行: %v", err)
	} else if n > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"error":    "这条修复链上还有任务在跑，等它结束再续跑",
			"retry_of": root,
			"active":   n,
		})
		return
	}

	caller := ""
	if key, ok := identityFrom(c); ok {
		caller = key.Name
	}

	task := &store.Task{
		ID:       newID(),
		RepoPath: src.RepoPath,
		Problem:  problem,
		Kind:     store.TaskKindFix,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
		Caller:   caller,
		RetryOf:  root,
	}
	// 原任务的轮数上限与「允许改测试」没有落库，这里统一走默认值：
	// 续跑从严（默认不许改测试、默认轮数），比猜一个宽松的值安全。
	s.submitWithQuota(c, caller, task, queue.Job{
		TaskID:      task.ID,
		Repo:        src.RepoPath,
		Problem:     problem,
		TraceParent: traceParentFrom(c),
	})
}

// lockRetryChain 用一把按链名的短锁把「查在跑 + 建任务」包起来。
//
// 与仓库锁、并发配额锁的前缀分开（`retry:`），三者的加锁顺序固定为
// 「链锁 → 配额锁 → 仓库锁」，不会互相等成环。
//
// 锁拿不到时放行：续跑是低频操作，宁可偶尔多跑一次，
// 也不该因为锁服务抖一下就让用户点不动按钮。
func (s *Server) lockRetryChain(ctx context.Context, root string) func() {
	h, err := s.locker.AcquireWait(ctx, "retry:"+root, 5*time.Second, 2*time.Second)
	if err != nil {
		log.Printf("续跑幂等检查拿不到锁，本次放行: %v", err)
		return func() {}
	}
	return func() { _ = h.Release(context.Background()) }
}

func (s *Server) listTasks(c *gin.Context) {
	tasks, err := s.store.ListTasks(c.Request.Context(), 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": tasks})
}

func (s *Server) listSteps(c *gin.Context) {
	steps, err := s.store.ListSteps(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": steps})
}

// downloadPatch 把任务产出的补丁作为文件返回。
//
// 为什么要有这个接口：在此之前，补丁只能从任务详情的 JSON 里抠出来，
// 中间还要处理转义；而「拿到一个能直接 git apply 的文件」是这条链路上
// 最朴素的诉求。
func (s *Server) downloadPatch(c *gin.Context) {
	task, err := s.store.GetTask(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	// 跑一半的 diff 只是中间快照，拿它去 apply 只会得到一堆冲突
	if !terminal(task.Status) {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "任务尚未结束，暂无可用补丁",
			"status": task.Status,
		})
		return
	}
	if strings.TrimSpace(task.Diff) == "" {
		c.JSON(http.StatusNotFound, gin.H{
			"error":  "该任务没有产生补丁",
			"status": task.Status,
		})
		return
	}

	c.Header("Content-Type", "text/x-patch; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.patch"`, task.ID))
	c.String(http.StatusOK, task.Diff)
}

// applyPatch 把一个已通过验证的补丁打回原仓库。
//
// 这是「自动修复」闭环的最后一步。在这之前系统产出的是 diff 文本，
// 用户还得自己 git apply——而 apply 恰恰是最容易失败的一步：
// CRLF、基线漂移、目录被移动，任何一样都会让人卡住。
//
// 四道闸门，缺一不可：
//  1. 只接受 succeeded：失败任务的 diff 是没通过验证的半成品，
//     把它打进仓库等于绕过了整个验证环节；
//  2. 必须持仓库锁，和修复任务共用同一把——否则会和正在跑的 agent 撞车；
//  3. 当前 HEAD 必须等于补丁基线，否则补丁会打在错误的内容上，
//     成功应用也可能是一次静默损坏；
//  4. 只打回任务自己的仓库。补丁属于哪个仓库是任务自己的属性，
//     不收调用方指定，少一个能打错的地方。
func (s *Server) applyPatch(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := s.store.GetTask(ctx, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	if task.Status != store.StatusSucceeded {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "只有验证通过的任务才能应用补丁",
			"status": task.Status,
		})
		return
	}
	if strings.TrimSpace(task.Diff) == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "该任务没有产生补丁"})
		return
	}
	if task.BaseCommit == "" {
		// 基线是后来才采集的，历史任务补不回来。这里如实拒绝，
		// 而不是「没有基线就直接 apply」——那正好放弃了唯一的安全检查。
		c.JSON(http.StatusConflict, gin.H{
			"error": "该任务没有记录基线提交（早于基线采集），无法确认补丁是否错位，请重新提交修复任务",
		})
		return
	}

	name, err := coord.RepoName(task.RepoPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h, err := s.locker.AcquireWait(ctx, name, s.cfg.RepoLockTTL, s.cfg.RepoLockWait)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error":  "仓库正忙，稍后重试",
			"detail": err.Error(),
		})
		return
	}
	defer func() { _ = h.Release(context.Background()) }()

	head, err := workspace.Head(ctx, task.RepoPath)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "读取仓库基线失败", "detail": err.Error()})
		return
	}
	if head != task.BaseCommit {
		c.JSON(http.StatusConflict, gin.H{
			"error":    "仓库已变更，补丁不再基于当前 HEAD；直接应用会造成错位，请重新提交修复任务",
			"expected": task.BaseCommit,
			"actual":   head,
		})
		return
	}

	res, err := workspace.ApplyPatch(ctx, task.RepoPath, task.Diff)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "应用补丁失败", "detail": err.Error()})
		return
	}

	log.Printf("任务 %s 的补丁已应用到 %s（%d 个文件）", task.ID, task.RepoPath, res.Files)
	c.JSON(http.StatusOK, gin.H{
		"applied":     true,
		"id":          task.ID,
		"repo":        task.RepoPath,
		"base_commit": head,
		"files":       res.Files,
	})
}

// deleteCase 下架一条案例。
//
// 为什么必须有这个接口：案例会被当成「下次遇到类似问题的参考答案」塞进 prompt。
// 一条修错了的案例会持续污染后续所有相似任务，而人能做的只有干看着——
// 除非系统允许把它撤掉。案例 ID 就是当初那条任务的 ID，调用方不用另找。
func (s *Server) deleteCase(c *gin.Context) {
	if s.caseMode == "off" {
		// 空实现删不掉任何东西，回 200 就是在撒谎
		c.JSON(http.StatusConflict, gin.H{"error": "案例库未启用（未配置 MILVUS_ADDR）"})
		return
	}

	id := c.Param("id")
	n, err := s.cases.Delete(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if n == 0 {
		// 删不存在的案例不算错误，但也不该假装删掉了
		c.JSON(http.StatusNotFound, gin.H{"error": "案例不存在或已被下架", "id": id})
		return
	}

	log.Printf("案例 %s 已下架", id)
	c.JSON(http.StatusOK, gin.H{"id": id, "deleted": n})
}

func (s *Server) stats(c *gin.Context) {
	st, err := s.store.Stats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, st)
}

type verifyReq struct {
	Repo string `json:"repo" binding:"required"`
}

// verifyRepo 把「只验证」也做成异步任务。
//
// 之前是同步跑：一次 go build + vet + test 最长 300 秒，全压在 API 实例上。
// 这和「API 只做轻活、执行交给 worker」的架构是矛盾的——一个 verify 就能把
// 接请求的进程占住，同时提交任务和 SSE 都会跟着变慢。
//
// 改成任务之后还白捡三件事：可取消、有 SSE、结果落库可查。
func (s *Server) verifyRepo(c *gin.Context) {
	var req verifyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	caller := ""
	if key, ok := identityFrom(c); ok {
		caller = key.Name
	}

	task := &store.Task{
		ID:       newID(),
		RepoPath: req.Repo,
		Kind:     store.TaskKindVerify,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
		Caller:   caller,
	}
	// 验证和修复抢的是同一批 worker，所以同样要过并发配额
	s.submitWithQuota(c, caller, task, queue.Job{TaskID: task.ID, Repo: req.Repo})
}
