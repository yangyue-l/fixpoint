package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// MySQL 是正式实现（gorm）。
//
// 为什么从手写 SQL 换成 gorm：CRUD 样板代码占了原文件八成篇幅，
// 同样的语义换成 gorm 只要一半行数，省下的注意力放在索引和事务边界上。
// 代价是「生成的 SQL 长什么样」不再一眼可见，所以两处最容易踩的坑
// 在 normalizeDSN 里显式处理，而不是靠默认值碰运气。
type MySQL struct {
	db *gorm.DB
}

// NewMySQL 建立连接池并验证连通性。
func NewMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	gdb, err := gorm.Open(gormmysql.Open(normalizeDSN(dsn)), &gorm.Config{
		// 单条写入不需要隐式事务，关掉能少一次 BEGIN/COMMIT 往返
		SkipDefaultTransaction: true,
		// 只打慢查询和错误，不把每条 SQL 都刷到日志里
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("获取连接池失败: %w", err)
	}
	sqlDB.SetMaxOpenConns(20)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(time.Hour)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("连接 MySQL 失败: %w", err)
	}
	return &MySQL{db: gdb}, nil
}

// normalizeDSN 补上两个必须的 DSN 参数，避免「换个环境就报错」。
//
//  1. parseTime=true：否则 DATETIME 扫不进 time.Time，会拿到 []byte。
//  2. clientFoundRows=true：MySQL 默认让 UPDATE 的 affected_rows 返回
//     「真正改变的行数」，值没变时返回 0。我们靠它判断任务是否存在，
//     不开这个参数就会把「内容没变的更新」误判成「任务不存在」。
func normalizeDSN(dsn string) string {
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		return dsn // 解析不了就原样交给 gorm，让它报原始错误
	}
	cfg.ParseTime = true
	cfg.ClientFoundRows = true
	return cfg.FormatDSN()
}

// TableName 让 gorm 用既有的表名，而不是默认的复数形式（tasks / steps）。
//
// 表结构由 migrations/001_init.sql 显式定义，不用 AutoMigrate：
// 建表语句要能被 review、能进变更评审，而不是运行时猜出来的。
func (Task) TableName() string { return "task" }

// TableName 同上。
func (Step) TableName() string { return "task_step" }

// CreateTask 写入新任务。
func (m *MySQL) CreateTask(ctx context.Context, t *Task) error {
	if err := m.db.WithContext(ctx).Create(t).Error; err != nil {
		return fmt.Errorf("写入任务失败: %w", err)
	}
	return nil
}

// UpdateTask 更新任务。
//
// 显式 Select 字段列表：gorm 的 Updates(struct) 默认跳过零值字段，
// 那样就永远清不掉 error / diff（任务从失败重跑成功时必须能清空）。
func (m *MySQL) UpdateTask(ctx context.Context, t *Task) error {
	res := m.db.WithContext(ctx).Model(t).
		Select("status", "stage", "ok", "steps", "elapsed_ms", "model", "summary", "diff", "base_commit", "resumed", "error",
			"updated_at",
			"tests_run", "changed_files", "changed_lines",
			"prompt_tokens", "completion_tokens", "total_tokens", "cost_micros").
		Updates(t)
	if res.Error != nil {
		return fmt.Errorf("更新任务失败: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// GetTask 按 ID 查任务。
func (m *MySQL) GetTask(ctx context.Context, id string) (*Task, error) {
	var t Task
	err := m.db.WithContext(ctx).Where("id = ?", id).Take(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询任务失败: %w", err)
	}
	t.fillDerived()
	return &t, nil
}

// ListTasks 按创建时间倒序列出任务。
func (m *MySQL) ListTasks(ctx context.Context, limit int) ([]*Task, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []*Task
	if err := m.db.WithContext(ctx).Order("created_at DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("查询任务列表失败: %w", err)
	}
	for _, t := range out {
		t.fillDerived()
	}
	return out, nil
}

// AppendStep 追加一条执行步骤。
func (m *MySQL) AppendStep(ctx context.Context, s *Step) error {
	if err := m.db.WithContext(ctx).Create(s).Error; err != nil {
		return fmt.Errorf("写入步骤失败: %w", err)
	}
	return nil
}

// ListSteps 按 seq 升序取某任务的全部步骤。
// 加 id 兜底排序：同一轮的多个工具调用 seq 相同，没有第二排序键顺序就不稳定。
func (m *MySQL) ListSteps(ctx context.Context, taskID string) ([]*Step, error) {
	var out []*Step
	if err := m.db.WithContext(ctx).
		Where("task_id = ?", taskID).
		Order("seq, id").
		Find(&out).Error; err != nil {
		return nil, fmt.Errorf("查询步骤失败: %w", err)
	}
	return out, nil
}

// CountInflight 实现 Store。
func (m *MySQL) CountInflight(ctx context.Context, caller string) (int, error) {
	if caller == "" {
		return 0, nil
	}
	var n int64
	err := m.db.WithContext(ctx).Model(&Task{}).
		Where("api_key = ?", caller).
		Where("status IN ?", []string{string(StatusPending), string(StatusRunning)}).
		Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("统计调用方在跑任务数失败: %w", err)
	}
	return int(n), nil
}

// CountActiveRetries 实现 Store。
func (m *MySQL) CountActiveRetries(ctx context.Context, retryOf string) (int, error) {
	if retryOf == "" {
		return 0, nil
	}
	var n int64
	err := m.db.WithContext(ctx).Model(&Task{}).
		Where("retry_of = ?", retryOf).
		Where("status IN ?", []string{string(StatusPending), string(StatusRunning)}).
		Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("统计修复链在跑任务数失败: %w", err)
	}
	return int(n), nil
}

// Stats 只统计已终态的任务，跑一半的不该参与成功率计算。

func (m *MySQL) Stats(ctx context.Context) (*Stats, error) {
	var row struct {
		Total      int64
		Succeeded  int64
		AvgSteps   float64 `gorm:"column:avg_steps"`
		AvgElapsed float64 `gorm:"column:avg_elapsed_ms"`
		AvgTokens  float64 `gorm:"column:avg_tokens"`
		TotalCost  int64   `gorm:"column:total_cost_micros"`
	}
	err := m.db.WithContext(ctx).Model(&Task{}).
		Select(`COUNT(*) AS total,
		        COALESCE(SUM(ok), 0) AS succeeded,
		        COALESCE(AVG(steps), 0) AS avg_steps,
		        COALESCE(AVG(elapsed_ms), 0) AS avg_elapsed_ms,
		        COALESCE(AVG(total_tokens), 0) AS avg_tokens,
		        COALESCE(SUM(cost_micros), 0) AS total_cost_micros`).
		Where("status IN ?", []string{string(StatusSucceeded), string(StatusFailed)}).
		Scan(&row).Error
	if err != nil {
		return nil, fmt.Errorf("统计失败: %w", err)
	}

	st := &Stats{
		Total:           row.Total,
		Succeeded:       row.Succeeded,
		Failed:          row.Total - row.Succeeded,
		AvgSteps:        row.AvgSteps,
		AvgElapsedM:     row.AvgElapsed,
		AvgTokens:       row.AvgTokens,
		TotalCostMicros: row.TotalCost,
	}
	if st.Total > 0 {
		st.SuccessRate = float64(st.Succeeded) / float64(st.Total)
	}
	st.TotalCostYuan = float64(st.TotalCostMicros) / 1e6

	// 在跑的任务数单独查一次：上面那条按「已结束」过滤，减不出未结束的数量。
	// 两条查询而不是一条 UNION，是为了让 SQL 一眼能读懂。
	var inflight int64
	err = m.db.WithContext(ctx).Model(&Task{}).
		Where("status IN ?", []string{string(StatusPending), string(StatusRunning)}).
		Count(&inflight).Error
	if err != nil {
		return nil, fmt.Errorf("统计在跑任务数失败: %w", err)
	}
	st.Inflight = inflight
	return st, nil
}

// Close 关闭连接池。
func (m *MySQL) Close() error {
	sqlDB, err := m.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
