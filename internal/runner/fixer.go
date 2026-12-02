package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/cases"
	"github.com/liu/fixpoint/internal/config"
	"github.com/liu/fixpoint/internal/coord"
	"github.com/liu/fixpoint/internal/verify"
)

// Request 是一次「带护栏的修复」请求。
//
// 它刻意只描述「要修什么」，不描述「谁发起的」：加仓库锁、召回历史案例、
// 跑引擎这三件事，对 HTTP 任务、MCP 工具调用、命令行来说是同一件事。
// 之前三个入口各写一遍，结果是 HTTP 有锁有召回、MCP 和 CLI 裸跑引擎——
// 同一个仓库被 CLI 和 worker 同时改这种事故，只差一次巧合。
type Request struct {
	Repo          string
	Problem       string
	MaxIterations int
	AllowTestEdit bool

	// CaseID 是写入案例库时的主键，同时充当日志里的任务标识。
	// 为空表示这次修复不入库（比如只想跑一次、不想污染召回结果）。
	CaseID string

	// WorkID 是工作区目录的命名依据。续跑要靠它找回上一次失败留下的现场，
	// 所以同一条修复链上的所有尝试必须传同一个值（链的第一次尝试的 ID）。
	// 为空则用随机目录，续跑自然也就无从谈起。
	WorkID string
	// ResumeDir 非空时优先复用该工作区；复不上（已被清理）则回落到新建。
	ResumeDir string
	// KeepOnFailure 表示未通过时保留工作区，供下一次续跑接上。
	KeepOnFailure bool

	// StillValid 在拿到仓库锁之后、开跑之前调用。返回 false 表示这个任务
	// 已经不需要跑了——典型场景是消息重投，而另一个实例刚好把它跑完了。
	// 没有这道校验，排队等锁的那个实例会在锁释放后把同一个任务再跑一遍。
	StillValid func(context.Context) bool

	// OnEvent 是执行过程的实时回调，可为 nil。
	// HTTP 入口用它推 SSE + 落库，CLI 用它打进度，MCP 暂时不用。
	OnEvent func(agent.Event)
}

// ErrAbandoned 表示任务在等待仓库锁期间已经不需要跑了（别处已完成或已取消）。
//
// 它不是失败：任务本身有结论，只是轮不到这个实例写。调用方应当直接 ack，
// 而不是把它记成 failed —— 那会把「重复投递」算成一次真实的修复失败。
var ErrAbandoned = errors.New("任务已不需要执行")

// Engine 是执行内核依赖的模型引擎。
//
// 抽成接口只有一个目的：让「抢锁 → 召回 → 注入提示 → 存案例」整条链路
// 能在测试里跑完，不必真的调模型、真的等一分钟。
type Engine interface {
	Fix(ctx context.Context, repoRoot, problem string, opts agent.Options) (*agent.Report, error)
	VerifyRepo(ctx context.Context, repoRoot string) (verify.Result, error)
	Model() string
}

// Fixer 是三个入口共用的执行内核：抢仓库锁 → 召回历史案例 → 跑 agent → 存案例。
//
// 它不碰 store 和 bus：任务记录、事件推流是 HTTP 入口才有的概念，
// MCP 和 CLI 只需要「给我结果」。这条边界划清楚，三个入口才能真正共用一套逻辑。
type Fixer struct {
	engine Engine
	locker coord.Locker
	cases  cases.Store
	cfg    config.Config
}

// NewFixer 构造执行内核。locker 与 cases 允许为 nil（对应「不启用锁」「不启用案例库」）。
//
// 这里显式判空再转接口：*agent.Engine 的 nil 装进接口会变成「非 nil 接口」，
// 后面那句 f.engine == nil 就永远不成立，nil 指针照样被调用。
func NewFixer(engine *agent.Engine, locker coord.Locker, cs cases.Store, cfg config.Config) *Fixer {
	if engine == nil {
		return newFixer(nil, locker, cs, cfg)
	}
	return newFixer(engine, locker, cs, cfg)
}

func newFixer(engine Engine, locker coord.Locker, cs cases.Store, cfg config.Config) *Fixer {
	return &Fixer{engine: engine, locker: locker, cases: cs, cfg: cfg}
}

// Model 返回模型名，供 CLI 展示。
func (f *Fixer) Model() string {
	if f.engine == nil {
		return ""
	}
	return f.engine.Model()
}

// VerifyRepo 只做验证，不改任何文件，所以不需要仓库锁。
// 挂在 Fixer 上是为了让 MCP / CLI 只持有这一个句柄，而不是一手引擎一手内核。
func (f *Fixer) VerifyRepo(ctx context.Context, repo string) (verify.Result, error) {
	if f.engine == nil {
		return verify.Result{}, errors.New("执行内核缺少模型引擎")
	}
	return f.engine.VerifyRepo(ctx, repo)
}

// Fix 执行一次完整修复。
//
// 返回的 error 只表示「压根没跑起来」（锁抢不到、引擎初始化失败），
// 修没修好写在 Report.OK 里——那不是错误，是要给调用方看的结果。
func (f *Fixer) Fix(ctx context.Context, req Request) (*agent.Report, error) {
	if f.engine == nil {
		return nil, errors.New("执行内核缺少模型引擎")
	}

	// 锁丢失时取消执行：互斥前提没了，继续改文件可能和另一个实例撞车
	lockCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	h, err := f.acquireRepoLock(lockCtx, req.Repo)
	if err != nil {
		return nil, fmt.Errorf("获取仓库锁失败: %w", err)
	}
	defer func() {
		if relErr := h.Release(context.Background()); relErr != nil && !errors.Is(relErr, coord.ErrLockLost) {
			log.Printf("[%s] 释放仓库锁失败（%s）: %v", f.cfg.InstanceID, req.CaseID, relErr)
		}
	}()

	go func() {
		select {
		case <-h.Lost():
			log.Printf("[%s] %s 的仓库锁已丢失，中止执行", f.cfg.InstanceID, req.CaseID)
			cancel()
		case <-lockCtx.Done():
		}
	}()

	// 排队等锁期间，任务可能已经被别的实例跑完（消息重投 + 心跳误判）。
	// 拿到锁的第一件事是回头看一眼，否则这里会把同一个任务再执行一遍，
	// 白烧一轮 token，还会把结论覆盖成第二次的结果。
	if req.StillValid != nil && !req.StillValid(lockCtx) {
		log.Printf("[%s] %s 在排队等锁期间已有结论，放弃本次执行", f.cfg.InstanceID, req.CaseID)
		return nil, ErrAbandoned
	}

	// 开工前先看看历史上有没有修过类似的问题。召回失败不影响本次修复。
	hints := f.recallHints(lockCtx, req.Problem)
	if len(hints) > 0 {
		// 只推流不落库的话，客户端连得晚一点就永远看不到——
		// Pub/Sub 不保存历史，而这条信息对「这次为什么修得快」很关键。
		f.emit(req, agent.Event{
			Kind:    "hint",
			Content: fmt.Sprintf("召回 %d 条历史相似案例，最高相似度 %.3f", len(hints), hints[0].Score),
		})
	}

	rep, err := f.engine.Fix(lockCtx, req.Repo, req.Problem, agent.Options{
		MaxIterations: req.MaxIterations,
		AllowTestEdit: req.AllowTestEdit,
		Hints:         hints,
		WorkID:        req.WorkID,
		ResumeDir:     req.ResumeDir,
		KeepOnFailure: req.KeepOnFailure,
		OnEvent: func(ev agent.Event) {
			f.emit(req, ev)
		},
	})
	if err != nil {
		return nil, err
	}

	f.saveCase(lockCtx, req, rep)
	return rep, nil
}

// emit 把事件交给调用方的回调。回调为 nil 时什么都不做。
func (f *Fixer) emit(req Request, ev agent.Event) {
	if req.OnEvent == nil {
		return
	}
	req.OnEvent(ev)
}

// NewCaseID 生成一个不带任务记录时用的案例主键。
//
// 用纳秒时间戳而不是自增：案例库是多个实例共写的，
// 本地自增必然撞车，而撞车的表现是「一条案例被静默覆盖」——最难查的那种。
func NewCaseID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// recallHints 召回历史相似案例。
//
// 失败只告警不报错：案例库是「增强」，不是「依赖」。
// 它挂了顶多回到没有提示的老样子，不该让整个修复任务失败。
func (f *Fixer) recallHints(ctx context.Context, problem string) []agent.Hint {
	if f.cases == nil || !f.cfg.CasesEnabled() {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	got, err := f.cases.Recall(cctx, problem, f.cfg.CaseTopK)
	if err != nil {
		log.Printf("[%s] 召回历史案例失败（忽略，按无提示继续）: %v", f.cfg.InstanceID, err)
		return nil
	}

	hints := make([]agent.Hint, 0, len(got))
	for _, c := range got {
		// 相似度不够的宁可不给：噪音提示比没有提示更糟，
		// 它会把模型的注意力引到无关的代码上。
		if c.Score < float32(f.cfg.CaseMinScore) {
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
		log.Printf("[%s] 召回 %d 条历史案例，最高相似度 %.3f", f.cfg.InstanceID, len(hints), hints[0].Score)
	}
	return hints
}

// saveCase 把成功的修复写入案例库。
//
// 三个入口都写同一张表：CLI 上修好的问题，下次 HTTP 任务能召回，
// 反过来也一样。这是「共用内核」在数据上的体现。
func (f *Fixer) saveCase(ctx context.Context, req Request, rep *agent.Report) {
	if f.cases == nil || !f.cfg.CasesEnabled() || rep == nil || !rep.OK {
		return
	}
	if req.CaseID == "" {
		return
	}
	// 用不会被取消的 context：任务跑完时父 ctx 可能已经到点
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	err := f.cases.Add(cctx, cases.Case{
		ID:        req.CaseID,
		Repo:      req.Repo,
		Problem:   req.Problem,
		Summary:   rep.Summary,
		Diff:      rep.Diff,
		Steps:     rep.Steps,
		ElapsedMS: rep.Elapsed.Milliseconds(),
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		log.Printf("[%s] 写入案例库失败（忽略）: %v", f.cfg.InstanceID, err)
		return
	}
	// 这里只代表「入队成功」：真正的写入在 cases.Async 的 worker 里，
	// 由它打「已存入」的日志。写早了会让人以为案例已经能召回了。
	log.Printf("[%s] 案例 %s 已排队写入案例库", f.cfg.InstanceID, req.CaseID)
}

// acquireRepoLock 抢仓库级分布式锁，抢不到就在 cfg.RepoLockWait 内排队。
func (f *Fixer) acquireRepoLock(ctx context.Context, repo string) (*coord.Handle, error) {
	name, err := coord.RepoName(repo)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	h, err := f.locker.AcquireWait(ctx, name, f.cfg.RepoLockTTL, f.cfg.RepoLockWait)
	if err != nil {
		return nil, err
	}
	if waited := time.Since(start); waited > 200*time.Millisecond {
		log.Printf("[%s] 仓库 %s 有任务在跑，本次排队 %s 后拿到锁",
			f.cfg.InstanceID, repo, waited.Round(time.Millisecond))
	}
	return h, nil
}
