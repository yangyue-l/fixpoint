package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// 打真实 MySQL 的集成测试。未设置 MYSQL_DSN 时自动跳过，
// 保证 `go test ./...` 在没装数据库的机器上也是绿的。
//
//   $env:MYSQL_DSN="root:codebug123@tcp(127.0.0.1:3306)/codebug?charset=utf8mb4&parseTime=true&loc=Local"
//   go test ./internal/store/ -run MySQL -v
//
// 用独立库 codebug_test 而不是开发库，并且每次跑都重放
// migrations/001_init.sql——这样建表脚本本身也被验证，不会悄悄过期。

const testDBName = "codebug_test"

func newTestStore(t *testing.T) *MySQL {
	t.Helper()

	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		t.Skip("未设置 MYSQL_DSN，跳过真实 MySQL 集成测试")
	}
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 MYSQL_DSN 失败: %v", err)
	}

	// 先连到实例（不指定库）建测试库
	adminCfg := *cfg
	adminCfg.DBName = ""
	admin, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		t.Fatalf("连接 MySQL 失败: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec("CREATE DATABASE IF NOT EXISTS " + testDBName + " DEFAULT CHARSET utf8mb4"); err != nil {
		t.Fatalf("创建测试库失败: %v", err)
	}

	testCfg := *cfg
	testCfg.DBName = testDBName
	applyMigration(t, testCfg.FormatDSN())

	st, err := NewMySQL(context.Background(), testCfg.FormatDSN())
	if err != nil {
		t.Fatalf("初始化 store 失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cleanupTestRows(t, st)
	return st
}

// applyMigration 按文件名顺序重放 migrations/*.sql，
// 验证「代码里的模型」与「线上建表语句」一致，也验证迁移脚本本身可重放。
func applyMigration(t *testing.T, dsn string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "migrations", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("找不到迁移脚本: %v", err)
	}
	sort.Strings(files)

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", f, err)
		}
		for _, stmt := range splitSQL(string(raw)) {
			if _, err := db.Exec(stmt); err != nil {
				// 002 是 ALTER，重复执行会报 duplicate column；测试库每次重建，
				// 但同一个测试进程内会多次调用，所以这类错误直接忽略。
				if isAlreadyApplied(err) {
					continue
				}
				t.Fatalf("执行 %s 失败: %v\n语句: %s", filepath.Base(f), err, stmt)
			}
		}
	}
}

// isAlreadyApplied 判断迁移语句是否因为「已经执行过」而失败。
func isAlreadyApplied(err error) bool {
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		// 1060 duplicate column / 1061 duplicate key name
		return me.Number == 1060 || me.Number == 1061
	}
	return false
}

// splitSQL 去掉注释行后按分号切分。建表脚本里没有存储过程，
// 简单切分够用；真长出复杂脚本时该换正规 parser。
func splitSQL(s string) []string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		_, _ = b.WriteString(line)
		_, _ = b.WriteString("\n")
	}
	var out []string
	for _, stmt := range strings.Split(b.String(), ";") {
		if trimmed := strings.TrimSpace(stmt); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// cleanupTestRows 只删本测试产生的行，不碰开发库里的真实数据。
func cleanupTestRows(t *testing.T, st *MySQL) {
	t.Helper()
	ctx := context.Background()
	if err := st.db.WithContext(ctx).Exec(`DELETE FROM task_step WHERE task_id LIKE 'itest-%'`).Error; err != nil {
		t.Fatalf("清理测试步骤失败: %v", err)
	}
	if err := st.db.WithContext(ctx).Exec(`DELETE FROM task WHERE id LIKE 'itest-%'`).Error; err != nil {
		t.Fatalf("清理测试任务失败: %v", err)
	}
}

func testID(prefix string) string {
	return "itest-" + prefix + "-" + time.Now().Format("150405.000000")
}

// TestMySQLTaskLifecycle 覆盖任务的增查改与统计。
func TestMySQLTaskLifecycle(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	id := testID("life")

	task := &Task{ID: id, RepoPath: "D:/tmp-codebug-fixture", Problem: "折扣边界错误", Status: StatusPending, Model: "test-model"}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	if task.CreatedAt.IsZero() {
		t.Fatal("gorm 应该自动填充 created_at")
	}

	got, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if got.Status != StatusPending || got.RepoPath != task.RepoPath {
		t.Fatalf("查回来的内容不对: %+v", got)
	}

	// 终态更新：故意把 Error 从有值改成空，验证 Updates 不会跳过零值字段
	got.Status = StatusSucceeded
	got.OK = true
	got.Stage = "done"
	got.Steps = 7
	got.ElapsedMS = 48123
	got.Summary = "把 > 改成 >="
	got.Diff = "diff --git a/discount.go b/discount.go"
	got.Error = "上一轮残留的错误"
	// 验收强度与成本：这几列必须一起验。
	// UpdateTask 用的是白名单 Select，漏一个字段的表现不是报错，
	// 而是「写进去了但永远读不回来」——最安静的那种失效。
	got.TestsRun = 7
	got.ChangedFiles = 1
	got.ChangedLines = 2
	got.PromptTokens = 11400
	got.CompletionTokens = 1500
	got.TotalTokens = 12900
	got.CostMicros = 34800
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("更新任务失败: %v", err)
	}
	got.Error = ""
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("清空 error 失败: %v", err)
	}

	again, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("再次查询失败: %v", err)
	}
	if again.Status != StatusSucceeded || !again.OK || again.Steps != 7 || again.ElapsedMS != 48123 {
		t.Fatalf("更新没落库: %+v", again)
	}
	if again.Error != "" {
		t.Fatalf("error 应该被清空，实际 %q", again.Error)
	}
	if again.TestsRun != 7 || again.ChangedFiles != 1 || again.ChangedLines != 2 ||
		again.PromptTokens != 11400 || again.CompletionTokens != 1500 ||
		again.TotalTokens != 12900 || again.CostMicros != 34800 {
		t.Fatalf("验收强度/成本字段没落库: %+v", again)
	}
	// 元表示是读出来时算的派生值：34800 微元 = 0.0348 元
	if math.Abs(again.CostYuan-0.0348) > 1e-9 {
		t.Fatalf("cost_yuan 换算错了: %v", again.CostYuan)
	}
	if again.CreatedAt.IsZero() || again.UpdatedAt.IsZero() {
		t.Fatalf("时间字段没扫出来: created=%v updated=%v", again.CreatedAt, again.UpdatedAt)
	}

	list, err := st.ListTasks(ctx, 50)
	if err != nil {
		t.Fatalf("列表查询失败: %v", err)
	}
	found := false
	for _, x := range list {
		if x.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("列表里找不到刚创建的任务")
	}

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if stats.Total < 1 || stats.Succeeded < 1 {
		t.Fatalf("统计没算到这条任务: %+v", stats)
	}
	if stats.SuccessRate <= 0 || stats.SuccessRate > 1 {
		t.Fatalf("成功率越界: %v", stats.SuccessRate)
	}
	// 成本统计走的是 SUM/AVG 聚合，字段没落库时这里会是 0 而不是报错
	if stats.AvgTokens <= 0 {
		t.Fatalf("平均 token 应该大于 0，实际 %v", stats.AvgTokens)
	}
}

// TestMySQLUpdateNotFound 覆盖「更新不存在的任务」必须明确报错。
//
// 这里藏着 gorm + MySQL 的一个坑：默认 affected_rows 是「真正改变的行数」，
// 值没变时返回 0，会被误判成记录不存在。normalizeDSN 里开了 clientFoundRows
// 才对得上语义，所以这个用例同时也是那个参数的回归测试。
func TestMySQLUpdateNotFound(t *testing.T) {
	st := newTestStore(t)
	err := st.UpdateTask(context.Background(), &Task{ID: testID("missing"), Status: StatusFailed})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("应该返回 ErrNotFound，实际: %v", err)
	}
}

// TestMySQLNullColumns 覆盖历史数据里 summary/diff/error 为 NULL 的情况。
// 建表时这几列允许 NULL，扫描不进去就会把老任务读崩。
func TestMySQLNullColumns(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	id := testID("null")

	if err := st.db.WithContext(ctx).Exec(
		`INSERT INTO task (id, repo_path, problem, status) VALUES (?, ?, ?, 'pending')`,
		id, "D:/tmp/x", "历史任务",
	).Error; err != nil {
		t.Fatalf("插入 NULL 行失败: %v", err)
	}

	got, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("summary/diff/error 为 NULL 时不该报错: %v", err)
	}
	if got.Summary != "" || got.Diff != "" || got.Error != "" {
		t.Fatalf("NULL 应该读成空串，实际 summary=%q diff=%q error=%q", got.Summary, got.Diff, got.Error)
	}
}

// TestMySQLSteps 覆盖步骤追加与排序。
func TestMySQLSteps(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	id := testID("steps")

	if err := st.CreateTask(ctx, &Task{ID: id, RepoPath: "r", Problem: "p", Status: StatusRunning}); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}

	// 同一轮的两个工具调用 seq 相同，靠 id 兜底排序
	steps := []*Step{
		{TaskID: id, Seq: 1, Kind: "think", Content: "定位到折扣边界"},
		{TaskID: id, Seq: 2, Kind: "tool_call", ToolName: "read_file", Content: `{"path":"discount.go"}`},
		{TaskID: id, Seq: 2, Kind: "tool_result", ToolName: "read_file", Content: "package main"},
	}
	for _, s := range steps {
		if err := st.AppendStep(ctx, s); err != nil {
			t.Fatalf("追加步骤失败: %v", err)
		}
		if s.ID == 0 {
			t.Fatal("自增主键没回填")
		}
	}

	got, err := st.ListSteps(ctx, id)
	if err != nil {
		t.Fatalf("查询步骤失败: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应该有 3 条步骤，实际 %d 条", len(got))
	}
	if got[0].Content != "定位到折扣边界" {
		t.Fatalf("排序不对，第一条是 %q", got[0].Content)
	}
	if got[1].ID >= got[2].ID {
		t.Fatalf("同 seq 的步骤应该按 id 升序: %d vs %d", got[1].ID, got[2].ID)
	}
}

// TestMySQLCountInflight 覆盖按调用方统计在跑任务数。
// 用到 002 迁移加的 api_key 列与 (api_key, status) 索引。
func TestMySQLCountInflight(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	caller := testID("caller")

	tasks := []*Task{
		{ID: testID("i1"), Caller: caller, Status: StatusPending},
		{ID: testID("i2"), Caller: caller, Status: StatusRunning},
		{ID: testID("i3"), Caller: caller, Status: StatusSucceeded},
		{ID: testID("i4"), Caller: testID("other"), Status: StatusRunning},
	}
	for _, task := range tasks {
		task.RepoPath, task.Problem = "D:/tmp/x", "y"
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatalf("建任务失败: %v", err)
		}
	}

	n, err := st.CountInflight(ctx, caller)
	if err != nil {
		t.Fatalf("计数失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("应该有 2 个在跑，实际 %d", n)
	}

	// 终态化之后计数要降下来——这是「不需要显式减计数」的关键
	got, err := st.GetTask(ctx, tasks[0].ID)
	if err != nil {
		t.Fatalf("查任务失败: %v", err)
	}
	got.Status = StatusFailed
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if n, _ := st.CountInflight(ctx, caller); n != 1 {
		t.Fatalf("终态化后应剩 1 个，实际 %d", n)
	}
}

// TestMySQLClose 确认 Close 之后连接池真的关了。
func TestMySQLClose(t *testing.T) {
	st := newTestStore(t)
	if err := st.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if _, err := st.GetTask(context.Background(), "x"); err == nil {
		t.Fatal("关闭后查询应该报错")
	}
}
