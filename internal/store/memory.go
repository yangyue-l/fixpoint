package store

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Memory 是进程内实现，用于本地开发与单元测试。
// 注意：它不跨进程、不跨重启，生产必须用 MySQL。
type Memory struct {
	mu    sync.RWMutex
	tasks map[string]*Task
	steps map[string][]*Step
	seq   int64
}

// NewMemory 创建内存存储。
func NewMemory() *Memory {
	return &Memory{
		tasks: make(map[string]*Task),
		steps: make(map[string][]*Step),
	}
}

func (m *Memory) CreateTask(_ context.Context, t *Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	cp := *t
	m.tasks[t.ID] = &cp
	return nil
}

func (m *Memory) UpdateTask(_ context.Context, t *Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[t.ID]; !ok {
		return ErrNotFound
	}
	t.UpdatedAt = time.Now()
	cp := *t
	m.tasks[t.ID] = &cp
	return nil
}

func (m *Memory) GetTask(_ context.Context, id string) (*Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *t
	cp.fillDerived()
	return &cp, nil
}

func (m *Memory) ListTasks(_ context.Context, limit int) ([]*Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		cp := *t
		cp.fillDerived()
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) AppendStep(_ context.Context, s *Step) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	s.ID = m.seq
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	cp := *s
	m.steps[s.TaskID] = append(m.steps[s.TaskID], &cp)
	return nil
}

func (m *Memory) ListSteps(_ context.Context, taskID string) ([]*Step, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.steps[taskID]
	out := make([]*Step, 0, len(src))
	for _, s := range src {
		cp := *s
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// CountInflight 实现 Store。
func (m *Memory) CountInflight(_ context.Context, caller string) (int, error) {
	if caller == "" {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, t := range m.tasks {
		if t.Caller == caller && (t.Status == StatusPending || t.Status == StatusRunning) {
			n++
		}
	}
	return n, nil
}

// CountActiveRetries 实现 Store。
func (m *Memory) CountActiveRetries(_ context.Context, retryOf string) (int, error) {
	if retryOf == "" {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, t := range m.tasks {
		if t.RetryOf == retryOf && (t.Status == StatusPending || t.Status == StatusRunning) {
			n++
		}
	}
	return n, nil
}

// Stats 实现 Store。
func (m *Memory) Stats(_ context.Context) (*Stats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := &Stats{}
	var sumSteps, sumElapsed, sumTokens int64
	for _, t := range m.tasks {
		switch t.Status {
		case StatusSucceeded:
			st.Succeeded++
			st.Total++
		case StatusFailed:
			st.Failed++
			st.Total++
		}
		if t.Status == StatusSucceeded || t.Status == StatusFailed {
			sumSteps += int64(t.Steps)
			sumElapsed += t.ElapsedMS
			sumTokens += int64(t.TotalTokens)
			st.TotalCostMicros += t.CostMicros
		}
		if t.Status == StatusPending || t.Status == StatusRunning {
			st.Inflight++
		}
	}
	if st.Total > 0 {
		st.SuccessRate = float64(st.Succeeded) / float64(st.Total)
		st.AvgSteps = float64(sumSteps) / float64(st.Total)
		st.AvgElapsedM = float64(sumElapsed) / float64(st.Total)
		st.AvgTokens = float64(sumTokens) / float64(st.Total)
	}
	st.TotalCostYuan = float64(st.TotalCostMicros) / 1e6
	return st, nil
}

func (m *Memory) Close() error { return nil }
