// Package api 暴露 HTTP 接口：提交任务、查询状态、SSE 流式看执行过程。
//
// 这一层只管 HTTP，不含任何执行逻辑：提交任务 = 落库 + 投递队列，
// 真正的执行在 internal/runner 里，由队列驱动。
package api

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/auth"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/ratelimit"
	"github.com/liu/codebug/internal/store"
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
}

// Server 聚合 API 所需的全部依赖。
type Server struct {
	engine  *agent.Engine
	store   store.Store
	bus     broker.Bus
	locker  lock.Locker
	queue   queue.Queue
	keys    *auth.Set
	limiter ratelimit.Limiter
	worker  bool
	cfg     config.Config
}

// New 构造 API 服务。
//
// 注意这里已经没有并发闸门了：一期是 `chan struct{}` 信号量，
// 现在并发由队列的 prefetch 控制——信号量只能约束单进程，prefetch 能随实例数放大。
func New(engine *agent.Engine, cfg config.Config, d Deps) *Server {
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
	return &Server{
		engine:  engine,
		store:   d.Store,
		bus:     d.Bus,
		locker:  d.Locker,
		queue:   d.Queue,
		keys:    d.Keys,
		limiter: d.Limiter,
		worker:  cfg.Worker,
		cfg:     cfg,
	}
}

// Router 注册全部路由。
func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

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
			"auth":      s.keys.Len() > 0,
			"worker":    s.worker,
		})
	})

	v1 := r.Group("/api/v1")
	// 顺序不能换：先鉴权再限流，否则未认证请求也能消耗配额
	v1.Use(s.authMiddleware(), s.rateLimitMiddleware())
	{

		v1.POST("/tasks", s.createTask)
		v1.GET("/tasks", s.listTasks)
		v1.GET("/tasks/:id", s.getTask)
		v1.GET("/tasks/:id/steps", s.listSteps)
		v1.GET("/tasks/:id/events", s.streamEvents)
		v1.POST("/verify", s.verifyRepo)
		v1.GET("/stats", s.stats)
	}
	return r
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

	task := &store.Task{
		ID:       newID(),
		RepoPath: req.Repo,
		Problem:  req.Problem,
		Status:   store.StatusPending,
		Model:    s.cfg.Model,
	}
	if err := s.store.CreateTask(c.Request.Context(), task); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	job := queue.Job{
		TaskID:        task.ID,
		Repo:          req.Repo,
		Problem:       req.Problem,
		MaxIterations: req.MaxIterations,
		AllowTestEdit: req.AllowTestEdit,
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
		"status": task.Status,
		"events": fmt.Sprintf("/api/v1/tasks/%s/events", task.ID),
	})
}

func (s *Server) getTask(c *gin.Context) {
	task, err := s.store.GetTask(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	c.JSON(http.StatusOK, task)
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

func (s *Server) verifyRepo(c *gin.Context) {
	var req verifyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	res, err := s.engine.VerifyRepo(c.Request.Context(), req.Repo)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         res.OK,
		"stage":      res.Stage,
		"output":     res.Output,
		"elapsed_ms": res.Elapsed.Milliseconds(),
	})
}
