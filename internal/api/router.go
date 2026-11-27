// Package api 暴露 HTTP 接口：提交任务、查询状态、SSE 流式看执行过程。
package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/store"
)

// newID 生成任务 ID。
func newID() string { return uuid.NewString() }

// Deps 是 API 层的外部依赖。用结构体而不是长参数列表：
// 三期还要加队列（RabbitMQ），到时候只改这里，不动每个调用点。
type Deps struct {
	Store  store.Store
	Bus    broker.Bus  // 为空则退化为进程内事件总线
	Locker lock.Locker // 为空则退化为进程内锁
}

// Server 聚合 API 所需的全部依赖。
type Server struct {
	engine  *agent.Engine
	store   store.Store
	bus     broker.Bus
	locker  lock.Locker
	cfg     config.Config
	workers chan struct{} // 并发闸门：同时最多跑 N 个 agent
}

// New 构造 API 服务。并发上限取 cfg.MaxWorkers，
// 这个值不能大：每个 agent 都会起 git worktree 和 go 编译，非常吃 CPU。
func New(engine *agent.Engine, cfg config.Config, d Deps) *Server {
	maxWorkers := cfg.MaxWorkers
	if maxWorkers <= 0 {
		maxWorkers = 2
	}
	if d.Bus == nil {
		d.Bus = broker.NewLocal()
	}
	if d.Locker == nil {
		d.Locker = lock.NewLocal()
	}
	return &Server{
		engine:  engine,
		store:   d.Store,
		bus:     d.Bus,
		locker:  d.Locker,
		cfg:     cfg,
		workers: make(chan struct{}, maxWorkers),
	}
}

// Router 注册全部路由。
func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	// /healthz 直接暴露运行模式：多实例联调时一眼看出哪个实例连了 Redis、
	// 哪个还在跑进程内实现（后者说明配置漏了，跨实例 SSE 必然收不到事件）。
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":   "ok",
			"model":    s.cfg.Model,
			"instance": s.cfg.InstanceID,
			"bus":      s.bus.Mode(),
			"lock":     s.locker.Mode(),
			"workers":  cap(s.workers),
		})
	})

	v1 := r.Group("/api/v1")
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

	// 异步执行：agent 动辄运行一分钟，同步等会把网关和客户端都拖死
	go s.runTask(task.ID, req)

	c.JSON(http.StatusAccepted, gin.H{
		"id":     task.ID,
		"status": task.Status,
		"events": fmt.Sprintf("/api/v1/tasks/%s/events", task.ID),
	})
}

// runTask 是后台执行入口，所有 panic 必须在这里兜住，
// 否则一个任务崩掉会带走整个 HTTP 服务。
//
// 执行顺序是刻意的：先拿仓库锁 → 再占并发闸门 → 才真正跑 agent。
// 反过来会让排队等锁的任务白占一个 worker 槽位，把整台机器的吞吐拖死。
func (s *Server) runTask(taskID string, req createTaskReq) {
	// 放最前面 defer：它是最后执行的，保证「结束信号」一定在所有事件之后发出
	defer func() { _ = s.bus.Finish(context.Background(), taskID) }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// 锁丢失时取消执行：互斥前提没了，继续改文件可能和另一个实例的任务撞车
	lockCtx, cancelLock := context.WithCancel(ctx)
	defer cancelLock()

	defer func() {
		if r := recover(); r != nil {
			s.fail(ctx, taskID, fmt.Sprintf("执行 panic: %v", r))
		}
	}()

	h, err := s.acquireRepoLock(lockCtx, req.Repo)
	if err != nil {
		s.fail(ctx, taskID, fmt.Sprintf("获取仓库锁失败: %v", err))
		return
	}
	defer func() {
		if relErr := h.Release(context.Background()); relErr != nil && !errors.Is(relErr, lock.ErrLockLost) {
			log.Printf("[%s] 释放仓库锁失败（任务 %s）: %v", s.cfg.InstanceID, taskID, relErr)
		}
	}()

	go func() {
		select {
		case <-h.Lost():
			log.Printf("[%s] 任务 %s 的仓库锁已丢失，中止执行", s.cfg.InstanceID, taskID)
			cancelLock()
		case <-lockCtx.Done():
		}
	}()

	// 并发闸门：排队等待，而不是直接拒绝
	select {
	case s.workers <- struct{}{}:
	case <-lockCtx.Done():
		s.fail(ctx, taskID, "等待执行槽位时被取消")
		return
	}
	defer func() { <-s.workers }()

	task, err := s.store.GetTask(lockCtx, taskID)
	if err != nil {
		return
	}
	task.Status = store.StatusRunning
	_ = s.store.UpdateTask(lockCtx, task)

	rep, err := s.engine.Fix(lockCtx, req.Repo, req.Problem, agent.Options{
		MaxIterations: req.MaxIterations,
		AllowTestEdit: req.AllowTestEdit,
		OnEvent: func(ev agent.Event) {
			// 先广播再落库：实时性优先，落库慢一点不影响客户端观感
			if pubErr := s.bus.Publish(lockCtx, taskID, ev); pubErr != nil {
				log.Printf("[%s] 推送事件失败（任务 %s seq=%d）: %v", s.cfg.InstanceID, taskID, ev.Seq, pubErr)
			}
			_ = s.store.AppendStep(lockCtx, &store.Step{
				TaskID:   taskID,
				Seq:      ev.Seq,
				Kind:     ev.Kind,
				ToolName: ev.Tool,
				Content:  ev.Content,
			})
		},
	})
	if err != nil {
		s.fail(ctx, taskID, err.Error())
		return
	}

	// 终态必须落库：用不会被任务取消影响的 context
	wctx, wcancel := writeCtx(ctx)
	defer wcancel()

	task.OK = rep.OK
	task.Stage = rep.Verify.Stage
	task.Steps = rep.Steps
	task.ElapsedMS = rep.Elapsed.Milliseconds()
	task.Summary = rep.Summary
	task.Diff = rep.Diff
	if rep.OK {
		task.Status = store.StatusSucceeded
	} else {
		task.Status = store.StatusFailed
		task.Error = rep.Verify.Output
	}
	_ = s.store.UpdateTask(wctx, task)

	// 收尾事件也走推流，客户端据此关闭连接
	_ = s.bus.Publish(wctx, taskID, agent.Event{Kind: "done", Content: task.Stage})
}

// acquireRepoLock 抢仓库级分布式锁，抢不到就在 cfg.RepoLockWait 内排队。
func (s *Server) acquireRepoLock(ctx context.Context, repo string) (*lock.Handle, error) {
	name, err := lock.RepoName(repo)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	h, err := s.locker.AcquireWait(ctx, name, s.cfg.RepoLockTTL, s.cfg.RepoLockWait)
	if err != nil {
		return nil, err
	}
	if waited := time.Since(start); waited > 200*time.Millisecond {
		log.Printf("[%s] 仓库 %s 有任务在跑，本次排队 %s 后拿到锁",
			s.cfg.InstanceID, repo, waited.Round(time.Millisecond))
	}
	return h, nil
}

// writeCtx 返回一个不会被任务取消影响、但仍有超时的 context。
// 任务超时/被取消时，失败状态本身必须能落库，否则前端永远停在 running。
func writeCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
}

func (s *Server) fail(ctx context.Context, taskID, msg string) {
	wctx, cancel := writeCtx(ctx)
	defer cancel()

	task, err := s.store.GetTask(wctx, taskID)
	if err != nil {
		return
	}
	task.Status = store.StatusFailed
	task.Error = msg
	_ = s.store.UpdateTask(wctx, task)
	_ = s.bus.Publish(wctx, taskID, agent.Event{Kind: "error", Content: msg})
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
