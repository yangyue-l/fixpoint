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
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/broker"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/obs"
	"github.com/liu/fixpoint/internal/queue"
	"github.com/liu/fixpoint/internal/store"
	"github.com/liu/fixpoint/internal/workspace"
)

// taskTimeout 是单次任务的硬上限。agent 会自己控制轮数，
// 这里兜的是「模型卡住不回」和「go test 卡死」这类情况。
const taskTimeout = 30 * time.Minute

// Deps 是执行层的依赖。
type Deps struct {
	Engine *agent.Engine
	Store  store.Store
	Bus    broker.Bus
	Locker coord.Locker
	Cancel coord.Signal
	Cases  cases.Store
	Cfg    config.Config
	// Metrics 是本进程的指标注册表，为空时用一个丢弃的注册表——
	// 单测里没人看指标，这样就不必在每个调用点判空。
	Metrics *obs.Registry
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
	tasks  *obs.Counter
	active *obs.Gauge
}

// New 构造执行器。
func New(d Deps) *Runner {
	if d.Metrics == nil {
		d.Metrics = obs.NewRegistry()
	}
	return &Runner{
		d:  d,
		fx: NewFixer(d.Engine, d.Locker, d.Cases, d.Cfg),
		mx: &runMetrics{
			tasks:  d.Metrics.Counter("fixpoint_worker_tasks_total", "worker 处理完的任务数（按结果）"),
			active: d.Metrics.Gauge("fixpoint_worker_tasks_active", "worker 正在处理的任务数"),
		},
	}
}

// casePruneInterval 是案例保留期的检查频率。
// 清理是「迟早要做」的事，不是实时要求，没必要比 6 小时更勤。
const casePruneInterval = 6 * time.Hour

// Serve 消费队列直到 ctx 结束。
func (r *Runner) Serve(ctx context.Context, q queue.Queue) error {
	log.Printf("[%s] 开始消费任务队列（mode=%s）", r.d.Cfg.InstanceID, q.Mode())
	go r.pruneCases(ctx)     // 案例保留期，和消费循环同生命周期
	go r.sweepWorktrees(ctx) // 失败现场会保留，必须定期收
	return q.Consume(ctx, r.Handle)
}

// sweepInterval 是遗留工作区的检查频率。
//
// 和案例清理一样，这是「迟早要做」的事，不是实时要求，
// 没必要比 1 小时更勤——每次都要遍历临时目录并反查 git 归属。
const sweepInterval = time.Hour

// sweepWorktrees 定期清理没人认领的临时工作区。
//
// 为什么不能只靠启动时扫一次：以前失败也会删工作区，遗留只可能是进程被 kill
// 造成的，启动扫一次足够。现在失败会主动保留现场供续跑，一个跑几个月不重启的
// 实例就会一直攒目录，直到把临时盘吃满。
//
// 1 小时的门槛与「现场保鲜期」是同一个假设：单任务硬上限 30 分钟，复用时会刷新
// 目录时间戳，所以超过 1 小时没人动过的目录一定是没人要了。
func (r *Runner) sweepWorktrees(ctx context.Context) {
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// 用不会被取消的 context：清理进行到一半赶上进程退出，
			// 也应该把这一批删完，否则下次启动要从头再来一遍。
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			n, err := workspace.Sweep(cctx, os.TempDir(), time.Hour)
			cancel()
			if err != nil {
				log.Printf("[%s] 清理遗留工作区失败（下个周期再试）: %v", r.d.Cfg.InstanceID, err)
				continue
			}
			if n > 0 {
				log.Printf("[%s] 已清理 %d 个遗留工作区（超过 1 小时无人认领）",
					r.d.Cfg.InstanceID, n)
			}
		}
	}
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
	runCtx, _ = obs.Continue(runCtx, job.TraceParent)
	runCtx, span := obs.Start(runCtx, "task."+task.KindOrFix())
	defer func() { span.End("task_id", task.ID, "status", string(task.Status)) }()

	defer func() {
		if rec := recover(); rec != nil {
			if perr := r.fail(runCtx, task.ID, fmt.Sprintf("执行 panic: %v", rec)); perr != nil {
				log.Printf("[%s] 任务 %s panic 后落库失败: %v", r.d.Cfg.InstanceID, task.ID, perr)
			}
		}
	}()

	// 状态改成 running 放在抢锁之前：worker 接手的那一刻它就已经在跑了，
	// 只是在排队等仓库锁。等锁期间还显示 pending 会让调用方误以为消息丢了。
	//
	// 这里只改状态，不改 repo_path：更新语句的字段列表里没有它，
	// 写回去是无效操作（repo 为空时已经从任务记录回落到局部变量了）。
	task.Status = store.StatusRunning
	if err := r.d.Store.UpdateTask(runCtx, task); err != nil {
		// 写不进去也继续跑：任务记录还在，只是前端会多显示一会儿 pending。
		// 但不能静默——否则「任务一直 running」永远查不到原因。
		log.Printf("[%s] 任务 %s 置为 running 失败（继续执行）: %v", r.d.Cfg.InstanceID, task.ID, err)
	}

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

	// 续跑与「这条修复链的第一次尝试」共用一个工作区：链上所有尝试都指向
	// 同一个 root，目录名因此固定，失败留下的现场下一次能接着改。
	root := task.RetryOf
	if root == "" {
		root = task.ID
	}

	start := time.Now()
	var rep *agent.Report
	if task.KindOrFix() == store.TaskKindVerify {
		rep, err = r.verifyTask(runCtx, repo)
	} else {
		rep, err = r.fx.Fix(runCtx, Request{
			Repo:          repo,
			Problem:       r.resumePrompt(runCtx, task, problem),
			MaxIterations: job.MaxIterations,
			AllowTestEdit: job.AllowTestEdit,
			CaseID:        task.ID,
			WorkID:        root,
			ResumeDir:     resumeDir(task, root),
			// HTTP 入口有「再试一次」按钮，失败现场值得留；CLI / MCP 不传，
			// 一次性调用留着只会变成垃圾。
			KeepOnFailure: true,
			StillValid:    r.stillPending(task.ID),
			OnEvent: func(ev agent.Event) {
				// 先落库拿到 task_step.id，再广播：SSE 的 id 与回放共用同一个值，
				// 客户端（以及服务端自己的回放）才能可靠去重。
				// 落库失败也照常广播——实时性优先，这条只是没有 id，重连时靠回放补。
				step := &store.Step{
					TaskID:   task.ID,
					Seq:      ev.Seq,
					Kind:     ev.Kind,
					ToolName: ev.Tool,
					Content:  ev.Content,
				}
				if err := r.d.Store.AppendStep(runCtx, step); err != nil {
					log.Printf("[%s] 写入步骤失败（任务 %s seq=%d）: %v",
						r.d.Cfg.InstanceID, task.ID, ev.Seq, err)
				} else {
					ev.ID = step.ID
				}
				if pubErr := r.d.Bus.Publish(runCtx, task.ID, ev); pubErr != nil {
					log.Printf("[%s] 推送事件失败（任务 %s seq=%d）: %v", r.d.Cfg.InstanceID, task.ID, ev.Seq, pubErr)
				}
			},
		})
	}
	if err != nil {
		// 任务已有结论（重投 + 心跳误判时常见）：ack 掉即可，不能记成失败。
		if errors.Is(err, ErrAbandoned) {
			log.Printf("[%s] 任务 %s 已有结论，本次执行放弃", r.d.Cfg.InstanceID, task.ID)
			return nil
		}
		// 进程正在退出（ctx 被取消）时不能把任务判死：
		// 它只是被中断了，应该回到队列让别的实例接着跑。
		if ctx.Err() != nil {
			return fmt.Errorf("任务 %s 执行被中断，等待重投: %w", task.ID, err)
		}
		// 调用方取消不是失败：记成 failed 会污染成功率统计，
		// 而且下次有人看统计时会以为这条是真跑挂了。
		if canceledByCaller.Load() {
			return r.markCanceled(runCtx, task)
		}
		return r.fail(runCtx, task.ID, err.Error())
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
	// 基线必须和补丁一起落库：只有 diff 没有基线，事后既判断不了补丁
	// 还能不能打上，也说不清它是基于哪个版本产出的。
	task.BaseCommit = rep.BaseCommit
	// 续跑有没有真的接上，必须记下来。它区分「接着上次改」和「现场没了、
	// 从 HEAD 重跑」——两者的成本和结论都不一样，光看状态看不出来。
	task.Resumed = rep.Resumed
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
	// 终态写不进去就不能假装成功：任务会永远停在 running，而消息已经 ack。
	// 返回 error 让队列把它转入死信，至少有人能看到。
	if err := r.persistTerminal(wctx, task); err != nil {
		return fmt.Errorf("写入任务 %s 终态失败: %w", task.ID, err)
	}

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
		slog.Bool("usage_known", rep.UsageKnown),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
	)
	r.mx.tasks.Inc("status", string(task.Status))

	// 收尾事件也走推流，客户端据此关闭连接
	_ = r.d.Bus.Publish(wctx, task.ID, agent.Event{Kind: "done", Content: task.Stage})
	return nil
}

// persistTerminal 写任务终态。失败重试一次：一次 DB 抖动不该让任务永远停在
// running；两次都失败就返回错误，让队列把消息转入死信，至少能被看到。
func (r *Runner) persistTerminal(ctx context.Context, task *store.Task) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if err = r.d.Store.UpdateTask(ctx, task); err == nil {
			return nil
		}
		if attempt == 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	log.Printf("[%s] 写入任务 %s 终态失败（任务可能停留在旧状态）: %v",
		r.d.Cfg.InstanceID, task.ID, err)
	return err
}

func (r *Runner) fail(ctx context.Context, taskID, msg string) error {
	wctx, cancel := writeCtx(ctx)
	defer cancel()

	task, err := r.d.Store.GetTask(wctx, taskID)
	if err != nil {
		log.Printf("[%s] 任务 %s 失败后读取任务记录失败: %v", r.d.Cfg.InstanceID, taskID, err)
		return fmt.Errorf("读取任务 %s 失败: %w", taskID, err)
	}
	task.Status = store.StatusFailed
	task.Error = msg
	if err := r.persistTerminal(wctx, task); err != nil {
		return fmt.Errorf("写入任务 %s 失败状态失败: %w", taskID, err)
	}
	_ = r.d.Bus.Publish(wctx, taskID, agent.Event{Kind: "error", Content: msg})
	r.mx.tasks.Inc("status", string(store.StatusFailed))
	slog.ErrorContext(wctx, "task.failed",
		slog.String("instance", r.d.Cfg.InstanceID),
		slog.String("task_id", taskID),
		slog.String("reason", msg),
	)
	return nil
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

// resumeDir 返回续跑要复用的工作区路径；首次尝试返回空（走新建）。
func resumeDir(task *store.Task, root string) string {
	if task.RetryOf == "" {
		return ""
	}
	return workspace.WorktreePath(root)
}

// resumePrompt 把上一次尝试的现场拼进问题描述。
//
// 只拼给执行时看，不覆盖库里的 problem：任务列表里该显示用户当初怎么描述的，
// 而不是一坨带验证输出的长文本。
func (r *Runner) resumePrompt(ctx context.Context, task *store.Task, problem string) string {
	if task.RetryOf == "" {
		return problem
	}
	prev, err := r.d.Store.GetTask(ctx, task.RetryOf)
	if err != nil {
		log.Printf("[%s] 读取上一次尝试 %s 失败（按首次尝试执行）: %v",
			r.d.Cfg.InstanceID, task.RetryOf, err)
		return problem
	}

	var sb strings.Builder
	_, _ = sb.WriteString(problem)
	_, _ = sb.WriteString("\n\n## 上一次尝试（续跑）\n")
	_, _ = fmt.Fprintf(&sb, "上一次尝试卡在 %s 阶段，没有通过验收。\n", prev.Stage)
	if e := strings.TrimSpace(prev.Error); e != "" {
		_, _ = sb.WriteString("上次的失败信息：\n```\n" + clipText(e, 1200) + "\n```\n")
	}
	_, _ = sb.WriteString("\n工作区里保留着上次的改动，请在此基础上继续，不要从头重来。\n")
	_, _ = sb.WriteString("如果你判断上次的方向是错的，先用 git diff 看清已经改了什么，回退这些改动再换思路。\n")
	return sb.String()
}

// stillPending 返回一个「这个任务还需要执行吗」的判断，供抢到锁之后复核。
func (r *Runner) stillPending(id string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		// 用不会被取消的 context：这把校验的时机恰好是在锁里，
		// 而传进来的 lockCtx 可能因为锁丢失已经取消了，用它查库会查不出结论。
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		t, err := r.d.Store.GetTask(qctx, id)
		if err != nil {
			// 查不到就别拦：宁可多跑一次，也不该因为一次库抖动把任务丢掉
			return true
		}
		return !terminal(t.Status)
	}
}

// clipText 按字符截断，避免把 UTF-8 切坏。
func clipText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "...（已截断）"
}

// markCanceled 把任务落成 canceled。
//
// 不复用 fail()：取消不是失败。任务确实没跑完，但它不是「出错了」——
// 混进失败率里会让统计和排查都变味。
func (r *Runner) markCanceled(ctx context.Context, task *store.Task) error {
	wctx, cancel := writeCtx(ctx)
	defer cancel()

	task.Status = store.StatusCanceled
	task.Error = "调用方取消"
	if err := r.persistTerminal(wctx, task); err != nil {
		return fmt.Errorf("写入任务 %s 取消状态失败: %w", task.ID, err)
	}
	r.mx.tasks.Inc("status", string(store.StatusCanceled))
	slog.WarnContext(wctx, "task.canceled",
		slog.String("instance", r.d.Cfg.InstanceID),
		slog.String("task_id", task.ID),
	)
	return nil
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
