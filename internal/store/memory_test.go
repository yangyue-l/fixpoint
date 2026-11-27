package store

import (
	"context"
	"testing"
)

// TestMemoryCountInflight 覆盖并发配额的计数口径：
// 只数 pending + running，终态不占配额；未启用鉴权的任务（Caller 为空）也不数。
func TestMemoryCountInflight(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()

	tasks := []*Task{
		{ID: "1", Caller: "k1", Status: StatusPending},
		{ID: "2", Caller: "k1", Status: StatusRunning},
		{ID: "3", Caller: "k1", Status: StatusSucceeded},
		{ID: "4", Caller: "k1", Status: StatusFailed},
		{ID: "5", Caller: "k2", Status: StatusRunning},
		{ID: "6", Caller: "", Status: StatusRunning},
	}
	for _, task := range tasks {
		if err := m.CreateTask(ctx, task); err != nil {
			t.Fatalf("建任务失败: %v", err)
		}
	}

	n, err := m.CountInflight(ctx, "k1")
	if err != nil {
		t.Fatalf("计数失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("k1 应该有 2 个在跑，实际 %d", n)
	}

	if n, _ := m.CountInflight(ctx, "k2"); n != 1 {
		t.Fatalf("k2 应该有 1 个在跑，实际 %d", n)
	}

	// 未启用鉴权的任务不参与配额计算
	if n, _ := m.CountInflight(ctx, ""); n != 0 {
		t.Fatalf("空调用方不该计数，实际 %d", n)
	}
	if n, _ := m.CountInflight(ctx, "不存在"); n != 0 {
		t.Fatalf("未知调用方应为 0，实际 %d", n)
	}

	// 任务结束后配额自动释放——不需要任何显式的减计数
	task, _ := m.GetTask(ctx, "1")
	task.Status = StatusSucceeded
	if err := m.UpdateTask(ctx, task); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if n, _ := m.CountInflight(ctx, "k1"); n != 1 {
		t.Fatalf("任务结束后 k1 应剩 1 个在跑，实际 %d", n)
	}
}

// TestMemoryStatsInflight 确认 Stats 里的 inflight 与「已结束」口径分开算。
//
// 两者混在一起的后果是 /metrics 上的在跑任务数永远是 0——
// 而那个数字恰恰是扩容时唯一会看的。
func TestMemoryStatsInflight(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()

	for _, task := range []*Task{
		{ID: "a", Status: StatusPending},
		{ID: "b", Status: StatusRunning},
		{ID: "c", Status: StatusSucceeded, OK: true, Steps: 4},
		{ID: "d", Status: StatusFailed},
	} {
		if err := m.CreateTask(ctx, task); err != nil {
			t.Fatalf("建任务失败: %v", err)
		}
	}

	st, err := m.Stats(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if st.Inflight != 2 {
		t.Fatalf("在跑任务应为 2，实际 %d", st.Inflight)
	}
	if st.Total != 2 || st.Succeeded != 1 || st.Failed != 1 {
		t.Fatalf("已结束任务的统计不对: %+v", st)
	}
}
