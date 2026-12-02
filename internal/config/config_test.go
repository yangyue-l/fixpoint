package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEnvInt 覆盖整数解析的三种输入。
//
// 关键约定：**非法输入回落默认值，不报错也不当 0**。
// 配错 MAX_WORKERS=abc 时如果变成 0，队列的 prefetch 就是 0——
// 任务一条都消费不了，而且日志上看不出原因。
func TestEnvInt(t *testing.T) {
	cases := []struct {
		raw  string
		def  int
		want int
	}{
		{"", 2, 2},
		{"5", 2, 5},
		{"abc", 2, 2},
		{"-1", 2, 2}, // 负数不是合法取值，回落
		{"0", 2, 2},  // envInt 用于「必须为正」的项，0 也回落
	}
	for _, c := range cases {
		if c.raw != "" {
			t.Setenv("FIXPOINT_TEST_INT", c.raw)
		}
		if got := envInt("FIXPOINT_TEST_INT", c.def); got != c.want {
			t.Errorf("envInt(%q, %d) = %d，期望 %d", c.raw, c.def, got, c.want)
		}
	}
}

// TestEnvIntAllowZero 覆盖「0 是合法值」的项（RedisDB、等待秒数、保留天数）。
func TestEnvIntAllowZero(t *testing.T) {
	t.Setenv("FIXPOINT_TEST_INT0", "0")
	if got := envIntAllowZero("FIXPOINT_TEST_INT0", 9); got != 0 {
		t.Fatalf("0 应该被接受，实际 %d", got)
	}
	t.Setenv("FIXPOINT_TEST_INT0", "-3")
	if got := envIntAllowZero("FIXPOINT_TEST_INT0", 9); got != 9 {
		t.Fatalf("负数应回落默认值，实际 %d", got)
	}
	t.Setenv("FIXPOINT_TEST_INT0", "abc")
	if got := envIntAllowZero("FIXPOINT_TEST_INT0", 9); got != 9 {
		t.Fatalf("非法输入应回落默认值，实际 %d", got)
	}
}

// TestEnvBool 覆盖布尔解析。
//
// 写错就当 false 太危险（会悄悄关掉一个开关），所以非法输入保持默认行为。
func TestEnvBool(t *testing.T) {
	trues := []string{"1", "true", "TRUE", "yes", "on", "  On  "}
	for _, raw := range trues {
		t.Setenv("FIXPOINT_TEST_BOOL", raw)
		if !envBool("FIXPOINT_TEST_BOOL", false) {
			t.Errorf("%q 应解析为 true", raw)
		}
	}
	falses := []string{"0", "false", "no", "off"}
	for _, raw := range falses {
		t.Setenv("FIXPOINT_TEST_BOOL", raw)
		if envBool("FIXPOINT_TEST_BOOL", true) {
			t.Errorf("%q 应解析为 false", raw)
		}
	}
	// 拼错的值不能改变默认行为
	t.Setenv("FIXPOINT_TEST_BOOL", "yess")
	if !envBool("FIXPOINT_TEST_BOOL", true) {
		t.Error("非法输入应保持默认值 true")
	}
	if envBool("FIXPOINT_TEST_BOOL", false) {
		t.Error("非法输入应保持默认值 false")
	}
}

// TestEnvFloat 覆盖相似度阈值这类小数配置。
func TestEnvFloat(t *testing.T) {
	t.Setenv("FIXPOINT_TEST_FLOAT", "0.62")
	if got := envFloat("FIXPOINT_TEST_FLOAT", 0.25); got != 0.62 {
		t.Fatalf("小数解析不对: %v", got)
	}
	t.Setenv("FIXPOINT_TEST_FLOAT", "abc")
	if got := envFloat("FIXPOINT_TEST_FLOAT", 0.25); got != 0.25 {
		t.Fatalf("非法输入应回落默认值: %v", got)
	}
}

// TestLoadDefaults 确认关键默认值不会悄悄变。
// 这些数字直接决定并发、超时与保留期，改错了很难从行为上看出来。
func TestLoadDefaults(t *testing.T) {
	// config/config.yaml 是本地实配。测试要保证「找不到配置文件」这条路径，
	// 所以切到临时目录，别让开发机上的配置影响断言。
	t.Chdir(t.TempDir())
	for _, k := range []string{
		"MAX_WORKERS", "AGENT_MAX_ITERATIONS", "REPO_LOCK_TTL_SEC",
		"CASE_TOP_K", "CASE_RETENTION_DAYS", "EMBEDDER", "REDIS_PREFIX",
		"CONFIG_FILE",
	} {
		t.Setenv(k, "") // 清空即走默认值
	}
	// 临时目录里没有配置文件，走的是「默认查找没找到 → 用内置默认值」这条路径
	cfg, err := Load()
	if err != nil {
		t.Fatalf("没有配置文件时不该报错: %v", err)
	}

	if cfg.MaxWorkers != 2 {
		t.Errorf("MAX_WORKERS 默认应为 2，实际 %d", cfg.MaxWorkers)
	}
	if cfg.MaxIterations != 40 {
		t.Errorf("AGENT_MAX_ITERATIONS 默认应为 40，实际 %d", cfg.MaxIterations)
	}
	if cfg.RepoLockTTL != 90*time.Second {
		t.Errorf("仓库锁 TTL 默认应为 90s，实际 %s", cfg.RepoLockTTL)
	}
	if cfg.CaseTopK != 3 || cfg.CaseRetentionDays != 90 {
		t.Errorf("案例默认值不对: topK=%d retention=%d", cfg.CaseTopK, cfg.CaseRetentionDays)
	}
	if cfg.Embedder != "hashing" {
		t.Errorf("默认 embedder 应为 hashing（本地模型要显式开启），实际 %q", cfg.Embedder)
	}
	if cfg.RedisPrefix != "fixpoint" {
		t.Errorf("Redis 前缀默认应为 fixpoint，实际 %q", cfg.RedisPrefix)
	}
}

// TestEnabledHelpers 确认「配了才算启用」这条约定。
// 空字符串必须等同于关闭，否则会在连不上的地址上白试一轮。
func TestEnabledHelpers(t *testing.T) {
	off := Config{}
	if off.CasesEnabled() || off.RedisEnabled() {
		t.Fatal("空配置应视为全部关闭")
	}
	on := Config{MilvusAddr: "127.0.0.1:19530", RedisAddr: "127.0.0.1:6379"}
	if !on.CasesEnabled() || !on.RedisEnabled() {
		t.Fatal("配了地址应视为启用")
	}
}

// TestValidate 确认只有模型密钥是硬性要求。
func TestValidate(t *testing.T) {
	if err := (Config{}).Validate(); err == nil {
		t.Fatal("没有密钥应该报错")
	}
	if err := (Config{APIKey: "x"}).Validate(); err != nil {
		t.Fatalf("有密钥不该报错: %v", err)
	}
}

// TestLoadDotEnv 覆盖 .env 的两条规则：
// 已存在的环境变量不被覆盖（真实环境优先），注释与空行被跳过。
func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "# 注释行\n\nFIXPOINT_TEST_DOTENV_KEPT=from-file\nFIXPOINT_TEST_DOTENV_NEW=\"quoted\"\nFIXPOINT_TEST_DOTENV_BAD\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写临时 .env 失败: %v", err)
	}

	t.Setenv("FIXPOINT_TEST_DOTENV_KEPT", "from-env")
	got := LoadDotEnv(path)
	if got != path {
		t.Fatalf("应返回实际读取的路径，实际 %q", got)
	}

	if v := os.Getenv("FIXPOINT_TEST_DOTENV_KEPT"); v != "from-env" {
		t.Fatalf(".env 不该覆盖已存在的环境变量，实际 %q", v)
	}
	if v := os.Getenv("FIXPOINT_TEST_DOTENV_NEW"); v != "quoted" {
		t.Fatalf("引号应被去掉，实际 %q", v)
	}
	// 文件不存在时静默跳过，不报错
	if got := LoadDotEnv(filepath.Join(dir, "不存在.env")); got != "" {
		t.Fatalf("文件不存在应返回空路径，实际 %q", got)
	}
}
