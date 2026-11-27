// Package runner 是任务执行层：从队列取任务 → 加仓库锁 → 跑 agent → 写结果。
//
// 为什么从 api 包里拆出来：一期 runTask 挂在 api.Server 上，HTTP 层和执行层
// 搅在一起，导致「只想起一个不接 HTTP 的 worker」做不到。拆开之后：
//   - api  只管 HTTP：收请求、投递、推 SSE
//   - runner 只管执行：消费、加锁、跑 agent、写结果
//   - cmd/server 两种都起，cmd/worker 只起执行层
package runner

import (
	"context"
	"errors"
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
	d Deps
}

// New 构造执行器。
func New(d Deps) *Runner { return &Runner{d: d} }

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

	// 锁丢失时取消执行：互斥前提没了，继续改文件可能和另一个实例撞车
	lockCtx, cancelLock := context.WithCancel(runCtx)
	defer cancelLock()

	defer func() {
		if rec := recover(); rec != nil {
			r.fail(runCtx, task.ID, fmt.Sprintf("执行 panic: %v", rec))
		}
	}()

	h, err := r.acquireRepoLock(lockCtx, repo)
	if err != nil {
		r.fail(runCtx, task.ID, fmt.Sprintf("获取仓库锁失败: %v", err))
		return nil
	}
	defer func() {
		if relErr := h.Release(context.Background()); relErr != nil && !errors.Is(relErr, lock.ErrLockLost) {
			log.Printf("[%s] 释放仓库锁失败（任务 %s）: %v", r.d.Cfg.InstanceID, task.ID, relErr)
		}
	}()

	go func() {
		select {
		case <-h.Lost():
			log.Printf("[%s] 任务 %s 的仓库锁已丢失，中止执行", r.d.Cfg.InstanceID, task.ID)
			cancelLock()
		case <-lockCtx.Done():
		}
	}()

	task.Status = store.StatusRunning
	task.RepoPath = repo
	_ = r.d.Store.UpdateTask(lockCtx, task)

	start := time.Now()
	// 开工前先看看历史上有没有修过类似的问题。召回失败不影响本次修复。
	hints := r.recallHints(lockCtx, problem)
	if len(hints) > 0 {
		// 既推流也落库：只推流的话，客户端连得晚一点就永远看不到——
		// Pub/Sub 不保存历史，而这条信息对「这次为什么修得快」很关键。
		ev := agent.Event{
			Kind:    "hint",
			Content: fmt.Sprintf("召回 %d 条历史相似案例，最高相似度 %.3f", len(hints), hints[0].Score),
		}
		_ = r.d.Bus.Publish(lockCtx, task.ID, ev)
		_ = r.d.Store.AppendStep(lockCtx, &store.Step{
			TaskID:  task.ID,
			Seq:     0, // 排在第 1 轮之前
			Kind:    ev.Kind,
			Content: ev.Content,
		})
	}

	rep, err := r.d.Engine.Fix(lockCtx, repo, problem, agent.Options{
		MaxIterations: job.MaxIterations,
		AllowTestEdit: job.AllowTestEdit,
		Hints:         hints,
		OnEvent: func(ev agent.Event) {
			// 先广播再落库：实时性优先，落库慢一点不影响客户端观感
			if pubErr := r.d.Bus.Publish(lockCtx, task.ID, ev); pubErr != nil {
				log.Printf("[%s] 推送事件失败（任务 %s seq=%d）: %v", r.d.Cfg.InstanceID, task.ID, ev.Seq, pubErr)
			}
			_ = r.d.Store.AppendStep(lockCtx, &store.Step{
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

	// 修成功的案例存进案例库，下次遇到类似问题能召回。
	// 只存成功的：失败案例的「结论」本身就是错的，拿去提示模型只会带偏。
	r.saveCase(runCtx, task, rep)
	return nil
}

// recallHints 召回历史相似案例。
//
// 失败只告警不报错：案例库是「增强」，不是「依赖」。
// 它挂了顶多回到没有提示的老样子，不该让整个修复任务失败。
func (r *Runner) recallHints(ctx context.Context, problem string) []agent.Hint {
	if r.d.Cases == nil || !r.d.Cfg.CasesEnabled() {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	got, err := r.d.Cases.Recall(cctx, problem, r.d.Cfg.CaseTopK)
	if err != nil {
		log.Printf("[%s] 召回历史案例失败（忽略，按无提示继续）: %v", r.d.Cfg.InstanceID, err)
		return nil
	}

	hints := make([]agent.Hint, 0, len(got))
	for _, c := range got {
		// 相似度不够的宁可不给：噪音提示比没有提示更糟，
		// 它会把模型的注意力引到无关的代码上。
		if c.Score < float32(r.d.Cfg.CaseMinScore) {
			continue
		}
		hints = append(hints, agent.Hint{
			Problem: c.Problem,
			Summary: c.Summary,
			Diff:    c.Diff,
			Score:   c.Score,
		})
	}
	if len(hints) > 0 {
		log.Printf("[%s] 召回 %d 条历史案例，最高相似度 %.3f", r.d.Cfg.InstanceID, len(hints), hints[0].Score)
	}
	return hints
}

// saveCase 把成功的修复写入案例库。
func (r *Runner) saveCase(ctx context.Context, task *store.Task, rep *agent.Report) {
	if r.d.Cases == nil || !r.d.Cfg.CasesEnabled() || rep == nil || !rep.OK {
		return
	}
	// 用不会被取消的 context：任务跑完时父 ctx 可能已经到点
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	err := r.d.Cases.Add(cctx, cases.Case{
		ID:        task.ID,
		Repo:      task.RepoPath,
		Problem:   task.Problem,
		Summary:   rep.Summary,
		Diff:      rep.Diff,
		Steps:     rep.Steps,
		ElapsedMS: rep.Elapsed.Milliseconds(),
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		log.Printf("[%s] 写入案例库失败（忽略）: %v", r.d.Cfg.InstanceID, err)
		return
	}
	log.Printf("[%s] 任务 %s 已存入案例库", r.d.Cfg.InstanceID, task.ID)
}

// acquireRepoLock 抢仓库级分布式锁，抢不到就在 cfg.RepoLockWait 内排队。
func (r *Runner) acquireRepoLock(ctx context.Context, repo string) (*lock.Handle, error) {
	name, err := lock.RepoName(repo)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	h, err := r.d.Locker.AcquireWait(ctx, name, r.d.Cfg.RepoLockTTL, r.d.Cfg.RepoLockWait)
	if err != nil {
		return nil, err
	}
	if waited := time.Since(start); waited > 200*time.Millisecond {
		log.Printf("[%s] 仓库 %s 有任务在跑，本次排队 %s 后拿到锁",
			r.d.Cfg.InstanceID, repo, waited.Round(time.Millisecond))
	}
	return h, nil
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
