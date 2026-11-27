// Package api 暴露 HTTP 接口：提交任务、查询状态、SSE 流式看执行过程。
//
// 这一层只管 HTTP，不含任何执行逻辑：提交任务 = 落库 + 投递队列，
// 真正的执行在 internal/runner 里，由队列驱动。
package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/liu/codebug/internal/auth"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cancel"
	"github.com/liu/codebug/internal/cases"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/metrics"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/ratelimit"
	"github.com/liu/codebug/internal/store"
	"github.com/liu/codebug/internal/trace"
)

// newID 生成任务 ID。
func newID() string { return uuid.NewString() }

// Deps 是 API 层的外部依赖。用结构体而不是长参数列表：
// 每加一个中间件只改这里，不动每个调用点。
type Deps struct {
	Store  store.Store
	Bus    broker.Bus  // 为空则退化为进程内事件总线
	Locker lock.Locker // 为空则退化为进程内锁
	Queue  queue.Queue // 为空则退化为进程内队列

	Keys    *auth.Set         // 为空表示不启用鉴权
	Limiter ratelimit.Limiter // 为空则退化为进程内限流
	// Cancel 是跨实例的取消信号。为空则退化为进程内实现。
	Cancel cancel.Signal
	// Cases 是案例库，只用于下架接口；为空则退化为空实现（下架直接拒绝）。
	Cases cases.Store
	// Metrics 是与 worker 共用的指标注册表；为空则自建一个。
	Metrics *metrics.Registry
	// CaseMode 是历史案例库的实现名（off / milvus），仅用于 /healthz 展示。
	CaseMode string
}

// Server 聚合 API 所需的全部依赖。
type Server struct {
	store    store.Store
	bus      broker.Bus
	locker   lock.Locker
	queue    queue.Queue
	keys     *auth.Set
	limiter  ratelimit.Limiter
	cancel   cancel.Signal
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
		d.Locker = lock.NewLocal()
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
		d.Cancel = cancel.NewLocal()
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
		metrics.WriteTaskStats(&b, st.Succeeded, st.Failed, st.Inflight)
	} else {
		// 库挂了也要输出 HTTP 指标：抓取端拿到半份数据，比拿到 500 有用得多
		log.Printf("采集任务指标失败（本次只输出 HTTP 指标）: %v", err)
	}

	metrics.WriteInstanceInfo(&b, []string{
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
	if caller != "" && s.cfg.MaxInflightPerCaller > 0 {
		if resp, ok := s.admit(c, caller); !ok {
			c.JSON(resp.code, resp.body)
			return
		}
	}

	task := &store.Task{
		ID:       newID(),
		RepoPath: req.Repo,
		Problem:  req.Problem,
		Kind:     store.TaskKindFix,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
		Caller:   caller,
	}
	s.submit(c, task, queue.Job{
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
	if ids, ok := trace.FromContext(c.Request.Context()); ok {
		return trace.Format(ids)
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
		_ = s.store.UpdateTask(c.Request.Context(), task)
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

// admit 检查调用方是否还能再提交一个任务。
//
// 「查计数 + 建任务」不是原子的：并发提交时两个请求都会读到 limit-1，双双通过。
// 所以用一把短命的分布式锁把这段包起来——复用仓库锁那套基础设施，
// 不必为此引入事务或额外的计数表。
//
// 锁拿不到时放行并告警：和限流器一样的取舍，可用性优先。
func (s *Server) admit(c *gin.Context, caller string) (errResp, bool) {
	ctx := c.Request.Context()
	limit := s.cfg.MaxInflightPerCaller

	h, err := s.locker.AcquireWait(ctx, "admit:"+caller, 5*time.Second, 2*time.Second)
	if err != nil {
		log.Printf("并发配额检查拿不到锁，本次放行: %v", err)
		return errResp{}, true
	}
	defer func() { _ = h.Release(context.Background()) }()

	n, err := s.store.CountInflight(ctx, caller)
	if err != nil {
		log.Printf("统计在跑任务数失败，本次放行: %v", err)
		return errResp{}, true
	}
	if n >= limit {
		return errResp{
			code: http.StatusTooManyRequests,
			body: gin.H{
				"error":          "该调用方在跑的任务数已达上限",
				"inflight":       n,
				"max":            limit,
				"retry_after_ms": 5000,
			},
		}, false
	}
	return errResp{}, true
}

// errResp 是拒绝提交时的响应。
type errResp struct {
	code int
	body gin.H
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
	// 验证和修复抢的是同一批 worker，所以同样要过并发配额
	if caller != "" && s.cfg.MaxInflightPerCaller > 0 {
		if resp, ok := s.admit(c, caller); !ok {
			c.JSON(resp.code, resp.body)
			return
		}
	}

	task := &store.Task{
		ID:       newID(),
		RepoPath: req.Repo,
		Kind:     store.TaskKindVerify,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
		Caller:   caller,
	}
	s.submit(c, task, queue.Job{TaskID: task.ID, Repo: req.Repo})
}
