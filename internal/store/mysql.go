package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	// MySQL 驱动通过 side-effect 注册
	_ "github.com/go-sql-driver/mysql"
)

// MySQL 是正式实现。DSN 必须带 parseTime=true，否则 DATETIME 扫不进 time.Time。
type MySQL struct {
	db *sql.DB
}

// NewMySQL 建立连接池并验证连通性。
func NewMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Hour)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 MySQL 失败: %w", err)
	}
	return &MySQL{db: db}, nil
}

const taskCols = `id, repo_path, problem, status, stage, ok, steps, elapsed_ms, model, summary, diff, error, created_at, updated_at`

func (m *MySQL) CreateTask(ctx context.Context, t *Task) error {
	now := time.Now()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now

	_, err := m.db.ExecContext(ctx, `
		INSERT INTO task (id, repo_path, problem, status, stage, ok, steps, elapsed_ms, model, summary, diff, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.RepoPath, t.Problem, string(t.Status), t.Stage, t.OK, t.Steps, t.ElapsedMS,
		t.Model, t.Summary, t.Diff, t.Error, t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("写入任务失败: %w", err)
	}
	return nil
}

func (m *MySQL) UpdateTask(ctx context.Context, t *Task) error {
	t.UpdatedAt = time.Now()
	res, err := m.db.ExecContext(ctx, `
		UPDATE task SET status=?, stage=?, ok=?, steps=?, elapsed_ms=?, model=?, summary=?, diff=?, error=?, updated_at=?
		WHERE id=?`,
		string(t.Status), t.Stage, t.OK, t.Steps, t.ElapsedMS, t.Model, t.Summary, t.Diff, t.Error, t.UpdatedAt, t.ID)
	if err != nil {
		return fmt.Errorf("更新任务失败: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) GetTask(ctx context.Context, id string) (*Task, error) {
	row := m.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM task WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

func (m *MySQL) ListTasks(ctx context.Context, limit int) ([]*Task, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := m.db.QueryContext(ctx, `SELECT `+taskCols+` FROM task ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("查询任务列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (m *MySQL) AppendStep(ctx context.Context, s *Step) error {
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	res, err := m.db.ExecContext(ctx, `
		INSERT INTO task_step (task_id, seq, kind, tool_name, content, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		s.TaskID, s.Seq, s.Kind, s.ToolName, s.Content, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("写入步骤失败: %w", err)
	}
	s.ID, _ = res.LastInsertId()
	return nil
}

func (m *MySQL) ListSteps(ctx context.Context, taskID string) ([]*Step, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT id, task_id, seq, kind, tool_name, content, created_at
		FROM task_step WHERE task_id = ? ORDER BY seq, id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("查询步骤失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Step
	for rows.Next() {
		var s Step
		if err := rows.Scan(&s.ID, &s.TaskID, &s.Seq, &s.Kind, &s.ToolName, &s.Content, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// Stats 只统计已终态的任务，跑一半的不该参与成功率计算。
func (m *MySQL) Stats(ctx context.Context) (*Stats, error) {
	var st Stats
	err := m.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(ok), 0),
		       COALESCE(AVG(steps), 0),
		       COALESCE(AVG(elapsed_ms), 0)
		FROM task WHERE status IN ('succeeded', 'failed')`).
		Scan(&st.Total, &st.Succeeded, &st.AvgSteps, &st.AvgElapsedM)
	if err != nil {
		return nil, fmt.Errorf("统计失败: %w", err)
	}
	st.Failed = st.Total - st.Succeeded
	if st.Total > 0 {
		st.SuccessRate = float64(st.Succeeded) / float64(st.Total)
	}
	return &st, nil
}

func (m *MySQL) Close() error { return m.db.Close() }

// rowScanner 同时兼容 *sql.Row 与 *sql.Rows。
type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(r rowScanner) (*Task, error) {
	var (
		t                     Task
		status                string
		summary, diff, errMsg sql.NullString
	)
	if err := r.Scan(&t.ID, &t.RepoPath, &t.Problem, &status, &t.Stage, &t.OK,
		&t.Steps, &t.ElapsedMS, &t.Model, &summary, &diff, &errMsg, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return nil, err
	}
	t.Status = Status(status)
	t.Summary = summary.String
	t.Diff = diff.String
	t.Error = errMsg.String
	return &t, nil
}
