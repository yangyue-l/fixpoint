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
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/liu/codebug/internal/agent"
	"github.com/liu/codebug/internal/broker"
	"github.com/liu/codebug/internal/cancel"
	"github.com/liu/codebug/internal/cases"
	"github.com/liu/codebug/internal/config"
	"github.com/liu/codebug/internal/lock"
	"github.com/liu/codebug/internal/metrics"
	"github.com/liu/codebug/internal/queue"
	"github.com/liu/codebug/internal/store"
	"github.com/liu/codebug/internal/trace"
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
	Cancel cancel.Signal
	Cases  cases.Store
	Cfg    config.Config
	// Metrics 是本进程的指标注册表，为空时用一个丢弃的注册表——
	// 单测里没人看指标，这样就不必在每个调用点判空。
	Metrics *metrics.Registry
}

// Runner 消费队列并执行任务。
type Runner struct {
	d  Deps
	fx *Fixer
	mx *runMetrics
}

// runMetrics 是执行层的指标句柄。
//
// worker 不接业务 HTTP，没有这些数字就只能靠日志数「跑了几个、几个失败」。
type runMetrics struct {
	tasks  *metrics.Counter
	active *metrics.Gauge
}

// New 构造执行器。
func New(d Deps) *Runner {
	if d.Metrics == nil {
		d.Metrics = metrics.New()
	}
	return &Runner{
		d:  d,
		fx: NewFixer(d.Engine, d.Locker, d.Cases, d.Cfg),
		mx: &runMetrics{
			tasks:  d.Metrics.Counter("codebug_worker_tasks_total", "worker 处理完的任务数（按结果）"),
			active: d.Metrics.Gauge("codebug_worker_tasks_active", "worker 正在处理的任务数"),
		},
	}
}

// casePruneInterval 是案例保留期的检查频率。
// 清理是「迟早要做」的事，不是实时要求，没必要比 6 小时更勤。
const casePruneInterval = 6 * time.Hour

// Serve 消费队列直到 ctx 结束。
func (r *Runner) Serve(ctx context.Context, q queue.Queue) error {
	log.Printf("[%s] 开始消费任务队列（mode=%s）", r.d.Cfg.InstanceID, q.Mode())
	go r.pruneCases(ctx) // 案例保留期，和消费循环同生命周期
	return q.Consume(ctx, r.Handle)
}

// pruneCases 定期清理过期案例。
//
// 为什么是定期而不是只在启动时做一次：跑几个月的实例永远不重启，
// 案例库就永远不清理——「只增不删」正是这一块最容易被诟病的地方。
func (r *Runner) pruneCases(ctx context.Context) {
	if !r.casePruneEnabled() {
		return
	}

	r.pruneCasesOnce(ctx)
	t := time.NewTicker(casePruneInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.pruneCasesOnce(ctx)
		}
	}
}

// casePruneEnabled 判断是否需要清理：没启用案例库，或两个清理条件都没开时不做。
//
// 两个条件是「或」的关系：保留期管太老的，条数上限管太多的，
// 只配其中一个也该生效。
func (r *Runner) casePruneEnabled() bool {
	if r.d.Cases == nil || !r.d.Cfg.CasesEnabled() {
		return false
	}
	return r.d.Cfg.CaseRetentionDays > 0 || r.d.Cfg.CaseMaxCount > 0
}

// pruneCasesOnce 执行一次清理。
func (r *Runner) pruneCasesOnce(ctx context.Context) {
	if !r.casePruneEnabled() {
		return
	}
	// 两件事都要做，且互不阻塞：按时间清理失败不该让按条数清理也跳过，
	// 反过来也一样——它们治的是两种不同的膨胀。
	r.pruneByAge(ctx)
	r.pruneByCount(ctx)
}

// pruneByAge 清掉早于保留期的案例。
//
// 用不会被取消的 context：清理进行到一半赶上进程退出，也应该把这一批删完，
// 否则下次启动会从头再来一遍（虽然幂等，但白跑一次全表删除）
func (r *Runner) pruneByAge(ctx context.Context) {
	if r.d.Cfg.CaseRetentionDays <= 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	cutoff := time.Now().AddDate(0, 0, -r.d.Cfg.CaseRetentionDays)
	n, err := r.d.Cases.DeleteBefore(cctx, cutoff)
	if err != nil {
		log.Printf("[%s] 清理过期案例失败（下个周期再试）: %v", r.d.Cfg.InstanceID, err)
		return
	}
	if n > 0 {
		log.Printf("[%s] 已清理 %d 条过期案例（早于 %s，保留 %d 天）",
			r.d.Cfg.InstanceID, n, cutoff.Format("2006-01-02"), r.d.Cfg.CaseRetentionDays)
	}
}

// pruneByCount 把案例总数压到上限以内，删最旧的。
//
// 为什么保留期不够：一个每天跑几十次的实例，90 天内轻松堆到几万条，
// 没有一条「过期」。而召回是 topK 取最近的几条，池子变大只会让相似度
// 分布更杂，命中率不会因此提高。
func (r *Runner) pruneByCount(ctx context.Context) {
	max := r.d.Cfg.CaseMaxCount
	if max <= 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	n, err := r.d.Cases.Trim(cctx, max)
	if err != nil {
		log.Printf("[%s] 清理超额案例失败（下个周期再试）: %v", r.d.Cfg.InstanceID, err)
		return
	}
	if n > 0 {
		log.Printf("[%s] 已清理 %d 条最旧的案例（总条数上限 %d）", r.d.Cfg.InstanceID, n, max)
	}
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

	r.mx.active.Add(1)
	defer r.mx.active.Add(-1)

	runCtx, cancel := context.WithTimeout(ctx, taskTimeout)
	defer cancel()

	// 接上提交任务那次请求的链路（老消息没有 traceparent 就新开一条），
	// 再为这次执行开一个 span：跨实例排查靠的就是 trace_id 一致。
	runCtx, _ = trace.Continue(runCtx, job.TraceParent)
	runCtx, span := trace.Start(runCtx, "task."+task.KindOrFix())
	defer func() { span.End("task_id", task.ID, "status", string(task.Status)) }()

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

	// 取消监听。为什么不能只靠 API 改库：任务可能正跑在别的实例上，
	// 那个实例根本不会去轮询数据库，只能靠信号叫停。
	var canceledByCaller atomic.Bool
	if r.d.Cancel != nil {
		ch, stop := r.d.Cancel.Watch(runCtx, task.ID)
		defer stop()
		go func() {
			select {
			case <-ch:
				canceledByCaller.Store(true)
				log.Printf("[%s] 任务 %s 收到取消信号，中止执行", r.d.Cfg.InstanceID, task.ID)
				cancel()
			case <-runCtx.Done():
			}
		}()
	}

	start := time.Now()
	var rep *agent.Report
	if task.KindOrFix() == store.TaskKindVerify {
		rep, err = r.verifyTask(runCtx, repo)
	} else {
		rep, err = r.fx.Fix(runCtx, Request{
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
	}
	if err != nil {
		// 进程正在退出（ctx 被取消）时不能把任务判死：
		// 它只是被中断了，应该回到队列让别的实例接着跑。
		if ctx.Err() != nil {
			return fmt.Errorf("任务 %s 执行被中断，等待重投: %w", task.ID, err)
		}
		// 调用方取消不是失败：记成 failed 会污染成功率统计，
		// 而且下次有人看统计时会以为这条是真跑挂了。
		if canceledByCaller.Load() {
			r.markCanceled(runCtx, task)
			return nil
		}
		r.fail(runCtx, task.ID, err.Error())
		return nil
	}

	// 取消信号与任务完成擦肩而过的情况：结果已经拿到，就按结果写。
	// 让任务从 canceled 翻回 succeeded 看着别扭，但比丢掉一次真实修复要好，
	// 何况调用方本来就想要这个结果，只是手快点早了。
	if canceledByCaller.Load() {
		log.Printf("[%s] 任务 %s 在取消信号到达前已完成，按实际结果落库", r.d.Cfg.InstanceID, task.ID)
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
	// 验收强度与成本一并落库：只存「成功/失败」，事后就没法区分
	// 「跑了两百条断言才通过」和「仓库压根没测试、编译过就算过」。
	task.TestsRun = rep.Verify.TestsRun
	task.ChangedFiles = rep.Change.Files
	task.ChangedLines = rep.Change.Lines()
	task.PromptTokens = rep.PromptTokens
	task.CompletionTokens = rep.CompletionTokens
	task.TotalTokens = rep.TotalTokens
	task.CostMicros = rep.CostMicros
	if rep.OK {
		task.Status = store.StatusSucceeded
	} else {
		task.Status = store.StatusFailed
		task.Error = rep.Verify.Output
	}
	_ = r.d.Store.UpdateTask(wctx, task)

	slog.InfoContext(runCtx, "task.done",
		slog.String("instance", r.d.Cfg.InstanceID),
		slog.String("task_id", task.ID),
		slog.String("status", string(task.Status)),
		slog.String("stage", task.Stage),
		slog.Int("steps", task.Steps),
		slog.Int("tests_run", task.TestsRun),
		slog.Int("changed_files", task.ChangedFiles),
		slog.Int("changed_lines", task.ChangedLines),
		slog.Int("total_tokens", task.TotalTokens),
		slog.Int64("cost_micros", task.CostMicros),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
	)
	r.mx.tasks.Inc("status", string(task.Status))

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
	r.mx.tasks.Inc("status", string(store.StatusFailed))
	slog.ErrorContext(wctx, "task.failed",
		slog.String("instance", r.d.Cfg.InstanceID),
		slog.String("task_id", taskID),
		slog.String("reason", msg),
	)
}

// verifyTask 只跑验证：不建 worktree、不改任何文件，所以不抢仓库锁。
//
// 返回值包成 agent.Report，是为了和修复任务共用同一段落库逻辑——
// 两条路径各写一遍终态处理，迟早出现「一种任务忘了写 stage」这种偏差。
func (r *Runner) verifyTask(ctx context.Context, repo string) (*agent.Report, error) {
	start := time.Now()
	res, err := r.fx.VerifyRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	return &agent.Report{OK: res.OK, Verify: res, Elapsed: time.Since(start)}, nil
}

// markCanceled 把任务落成 canceled。
//
// 不复用 fail()：取消不是失败。任务确实没跑完，但它不是「出错了」——
// 混进失败率里会让统计和排查都变味。
func (r *Runner) markCanceled(ctx context.Context, task *store.Task) {
	wctx, cancel := writeCtx(ctx)
	defer cancel()

	task.Status = store.StatusCanceled
	task.Error = "调用方取消"
	_ = r.d.Store.UpdateTask(wctx, task)
	r.mx.tasks.Inc("status", string(store.StatusCanceled))
	slog.WarnContext(wctx, "task.canceled",
		slog.String("instance", r.d.Cfg.InstanceID),
		slog.String("task_id", task.ID),
	)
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
