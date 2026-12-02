package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/liu/fixpoint/internal/agent"
	"github.com/liu/fixpoint/internal/store"
)

// streamEvents 用 SSE 把 agent 的执行过程实时推给客户端。
//
// 三件事的顺序都是刻意的，写错就会丢事件：
//
//  1. 先订阅事件总线，再回放落库步骤。反过来，「查库」和「订阅」之间产生的事件
//     会永久丢失。代价是回放与实时可能少量重复，客户端按 seq 去重即可。
//  2. 定时回查任务状态。Redis Pub/Sub 不保存历史——订阅晚于任务结束，
//     就永远等不到 done 信号，只能靠状态兜底，否则连接会挂死。
//  3. 定时发 SSE 注释行保活，避免 nginx / 网关把空闲连接掐掉。
func (s *Server) streamEvents(c *gin.Context) {
	taskID := c.Param("id")
	ctx := c.Request.Context()

	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no") // 关掉 nginx 缓冲，否则事件会被攒着不发

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "当前 ResponseWriter 不支持流式输出"})
		return
	}

	st := &eventStream{
		store:   s.store,
		gin:     c,
		flusher: flusher,
		taskID:  taskID,
		seen:    make(map[int64]struct{}),
	}

	// 已终态的任务不会再有新事件，直接回放落库的步骤即可
	if terminal(task.Status) {
		st.replay(ctx)
		st.done(task.Stage)
		return
	}

	ch, cancel := s.bus.Subscribe(ctx, taskID)
	defer cancel()

	// 晚连的客户端也能看到完整过程
	st.replay(ctx)

	ticker := time.NewTicker(s.cfg.SSEPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case ev, open := <-ch:
			if !open {
				// 总线关闭 = 任务结束（Finish）。实时事件早已推过，补 done 即可。
				st.done("stream closed")
				return
			}
			st.write(ev, ev.Kind)
			// 只有真正落库的事件才推进游标：写入失败时 ID 为 0，
			// 它没有对应的行，推进游标会让下一次回放跳过后面的事件。
			if isStepEvent(ev.Kind) && ev.ID > 0 {
				st.written++
			}

		case <-ticker.C:
			t, err := s.store.GetTask(ctx, taskID)
			if err != nil {
				continue
			}
			if terminal(t.Status) {
				st.replay(ctx) // 补上订阅晚到、实时事件漏收的部分
				st.done(t.Stage)
				return
			}
			st.keepAlive()
		}
	}
}

// eventStream 封装一次 SSE 连接的写出状态。
type eventStream struct {
	store    store.Store
	gin      *gin.Context
	flusher  http.Flusher
	taskID   string
	written  int                // 已经推给客户端的落库步骤条数，用于只补增量
	seen     map[int64]struct{} // 已经写出的 task_step.id，用于实时/回放去重
	finished bool               // 是否已发过 done，避免「任务自己发的 done」和「总线关闭」各发一次
}

// replay 把「还没推给客户端的落库步骤」补写一遍。
//
// 用游标只补增量，不做全量重放：全量重放在每次兜底时都会把整段历史再发一遍。
func (e *eventStream) replay(ctx context.Context) {
	steps, err := e.store.ListSteps(ctx, e.taskID)
	if err != nil {
		return
	}
	if e.written > len(steps) {
		e.written = 0 // 防御：存储被清空时从头补
	}
	for _, st := range steps[e.written:] {
		e.write(agent.Event{ID: st.ID, Seq: st.Seq, Kind: st.Kind, Tool: st.ToolName, Content: st.Content}, "history")
	}
	e.written = len(steps)
}

// write 输出一条 SSE 事件。写失败说明连接已断，直接放弃。
//
// 去重按 task_step.id：订阅后先回放、再消费实时事件，同一条落库事件
// 可能同时出现在两边，靠 id 只发一次。没有 id 的是控制事件（done/error），
// 它们本来就不会被回放，不需要去重。
//
// done 只发一次：任务自己发的 done 事件和「总线关闭」都会走到这里，
// 两遍结束标记会让客户端重复收尾。
func (e *eventStream) write(ev agent.Event, name string) {
	if name == "done" {
		if e.finished {
			return
		}
		e.finished = true
	}
	if ev.ID > 0 {
		if _, dup := e.seen[ev.ID]; dup {
			return
		}
		e.seen[ev.ID] = struct{}{}
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return
	}
	var line string
	if ev.ID > 0 {
		line = fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", ev.ID, name, body)
	} else {
		line = fmt.Sprintf("event: %s\ndata: %s\n\n", name, body)
	}
	if _, err := fmt.Fprint(e.gin.Writer, line); err != nil {
		return
	}
	e.flusher.Flush()
}

// done 发结束标记，客户端据此关闭连接。
func (e *eventStream) done(stage string) {
	e.write(agent.Event{Kind: "done", Content: stage}, "done")
}

// keepAlive 发一条 SSE 注释行。注释不会被客户端当成事件，只用来续命连接。
func (e *eventStream) keepAlive() {
	if _, err := fmt.Fprint(e.gin.Writer, ": keep-alive\n\n"); err != nil {
		return
	}
	e.flusher.Flush()
}

// terminal 判断任务是否已经不会再产生事件。
func terminal(s store.Status) bool {
	return s != store.StatusPending && s != store.StatusRunning
}

// isStepEvent 判断某类事件是否同时写入 task_step 表。
//
// 这里和 internal/agent 的 emit 类型有一份隐式约定：think / tool_call /
// tool_result / hint 会落库，done / error 是控制事件、不落库。
// 回放游标只能按落库事件推进，否则会把控制事件也算进步骤数，导致兜底时错位重发。
func isStepEvent(kind string) bool {
	switch kind {
	case "think", "tool_call", "tool_result", "hint":
		return true
	default:
		return false
	}
}
