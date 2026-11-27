// Package runner 是任务执行层：从队列取任务 → 加仓库锁 → 跑 agent → 写结果。
//
// 为什么从 api 包里拆出来：一期 runTask 挂在 api.Server 上，HTTP 层和执行层
// 搅在一起，导致「只想起一个不接 HTTP 的 worker」做不到。拆开之后：
//   - api  只管 HTTP：收请求、投递、推 SSE
//   - runner 只管执行：消费、加锁、跑 agent、写结果
//   - cmd/server 两种都起，cmd/worker 只起执行层
//
// 真正干活的那段（锁 + 召回 + 引擎）在 fixer.go 里，因为它不只服务于队列：
// MCP 与 CLI 也走同一条路，否则「同一个仓库被两个入口同时改」只是时间问题。
package runner

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cases"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/store"
)

// taskTimeout 是单次任务的硬上限。agent 会自己控制轮数，
// 这里兜的是「模型卡住不回」和「go test 卡死」这类情况。
const taskTimeout = 30 * time.Minute

// Deps 是执行层的依赖。
type Deps struct {
	Engine *agent.Engine
	Store  store.Store
	Bus    broker.Bus
	Locker lock.Locker
	Cases  cases.Store
	Cfg    config.Config
}

// Runner 消费队列并执行任务。
type Runner struct {
	d  Deps
	fx *Fixer
}

// New 构造执行器。
func New(d Deps) *Runner {
	return &Runner{
		d:  d,
		fx: NewFixer(d.Engine, d.Locker, d.Cases, d.Cfg),
	}
}

// Serve 消费队列直到 ctx 结束。
func (r *Runner) Serve(ctx context.Context, q queue.Queue) error {
	log.Printf("[%s] 开始消费任务队列（mode=%s）", r.d.Cfg.InstanceID, q.Mode())
	return q.Consume(ctx, r.Handle)
}

// Handle 执行一条任务消息。
//
// 返回 error 只表示「连任务记录都读不出来」这类基础设施失败，会被转入死信；
// 任务本身的成败写在 store 里，不靠返回值表达。
func (r *Runner) Handle(ctx context.Context, job queue.Job) error {
	task, err := r.d.Store.GetTask(ctx, job.TaskID)
	if err != nil {
		return fmt.Errorf("读取任务 %s 失败: %w", job.TaskID, err)
	}

	// 幂等保护：消息可能被重投（进程被杀、ack 丢失），任务已经跑完就别再跑一遍。
	if terminal(task.Status) {
		log.Printf("[%s] 任务 %s 已是终态 %s，跳过重复投递", r.d.Cfg.InstanceID, task.ID, task.Status)
		return nil
	}

	// 旧消息可能缺字段，回落到任务记录里的值
	repo, problem := job.Repo, job.Problem
	if repo == "" {
		repo = task.RepoPath
	}
	if problem == "" {
		problem = task.Problem
	}

	// 结束信号放在最外层 defer：它是最后执行的，保证在所有事件之后发出
	defer func() { _ = r.d.Bus.Finish(context.Background(), task.ID) }()

	runCtx, cancel := context.WithTimeout(ctx, taskTimeout)
	defer cancel()

	defer func() {
		if rec := recover(); rec != nil {
			r.fail(runCtx, task.ID, fmt.Sprintf("执行 panic: %v", rec))
		}
	}()

	// 状态改成 running 放在抢锁之前：worker 接手的那一刻它就已经在跑了，
	// 只是在排队等仓库锁。等锁期间还显示 pending 会让调用方误以为消息丢了。
	task.Status = store.StatusRunning
	task.RepoPath = repo
	_ = r.d.Store.UpdateTask(runCtx, task)

	start := time.Now()
	rep, err := r.fx.Fix(runCtx, Request{
		Repo:          repo,
		Problem:       problem,
		MaxIterations: job.MaxIterations,
		AllowTestEdit: job.AllowTestEdit,
		CaseID:        task.ID,
		OnEvent: func(ev agent.Event) {
			// 先广播再落库：实时性优先，落库慢一点不影响客户端观感
			if pubErr := r.d.Bus.Publish(runCtx, task.ID, ev); pubErr != nil {
				log.Printf("[%s] 推送事件失败（任务 %s seq=%d）: %v", r.d.Cfg.InstanceID, task.ID, ev.Seq, pubErr)
			}
			_ = r.d.Store.AppendStep(runCtx, &store.Step{
				TaskID:   task.ID,
				Seq:      ev.Seq,
				Kind:     ev.Kind,
				ToolName: ev.Tool,
				Content:  ev.Content,
			})
		},
	})
	if err != nil {
		// 进程正在退出（ctx 被取消）时不能把任务判死：
		// 它只是被中断了，应该回到队列让别的实例接着跑。
		if ctx.Err() != nil {
			return fmt.Errorf("任务 %s 执行被中断，等待重投: %w", task.ID, err)
		}
		r.fail(runCtx, task.ID, err.Error())
		return nil
	}

	// 终态必须落库：用不会被任务取消影响的 context
	wctx, wcancel := writeCtx(runCtx)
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
	_ = r.d.Store.UpdateTask(wctx, task)

	log.Printf("[%s] 任务 %s 完成: status=%s stage=%s steps=%d 耗时=%s",
		r.d.Cfg.InstanceID, task.ID, task.Status, task.Stage, task.Steps,
		time.Since(start).Round(time.Millisecond))

	// 收尾事件也走推流，客户端据此关闭连接
	_ = r.d.Bus.Publish(wctx, task.ID, agent.Event{Kind: "done", Content: task.Stage})
	return nil
}

func (r *Runner) fail(ctx context.Context, taskID, msg string) {
	wctx, cancel := writeCtx(ctx)
	defer cancel()

	task, err := r.d.Store.GetTask(wctx, taskID)
	if err != nil {
		return
	}
	task.Status = store.StatusFailed
	task.Error = msg
	_ = r.d.Store.UpdateTask(wctx, task)
	_ = r.d.Bus.Publish(wctx, taskID, agent.Event{Kind: "error", Content: msg})
	log.Printf("[%s] 任务 %s 失败: %s", r.d.Cfg.InstanceID, taskID, msg)
}

// writeCtx 返回一个不会被任务取消影响、但仍有超时的 context。
// 任务超时/被取消时，失败状态本身必须能落库，否则前端永远停在 running。
func writeCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
}

// terminal 判断任务是否已经不会再产生事件。
func terminal(s store.Status) bool {
	return s != store.StatusPending && s != store.StatusRunning
}
