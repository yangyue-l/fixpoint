package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeYAML(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	return path
}

// clearEnv 清掉所有会干扰断言的配置型环境变量。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"HTTP_ADDR", "MAX_WORKERS", "OPENAI_MODEL", "OPENAI_API_KEY",
		"REDIS_ADDR", "REPO_LOCK_TTL_SEC", "SSE_POLL_SEC", "WORKER",
		"RATE_LIMIT_RPM", "CASE_RETENTION_DAYS", "EMBEDDER", "CONFIG_FILE",
	} {
		t.Setenv(k, "")
	}
}

// TestLoadFromYAML 确认配置文件的值能落到 Config 上，且时间按秒正确换算。
func TestLoadFromYAML(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, `
http_addr: ":9999"
model: "test-model"
max_workers: 7
repo_lock_ttl_sec: 30
sse_poll_sec: 3
embedder: "ollama"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.HTTPAddr != ":9999" {
		t.Errorf("http_addr 未生效: %q", cfg.HTTPAddr)
	}
	if cfg.Model != "test-model" {
		t.Errorf("model 未生效: %q", cfg.Model)
	}
	if cfg.MaxWorkers != 7 {
		t.Errorf("max_workers 未生效: %d", cfg.MaxWorkers)
	}
	if cfg.RepoLockTTL != 30*time.Second {
		t.Errorf("repo_lock_ttl 秒转 duration 不对: %s", cfg.RepoLockTTL)
	}
	if cfg.SSEPollInterval != 3*time.Second {
		t.Errorf("sse_poll 秒转 duration 不对: %s", cfg.SSEPollInterval)
	}
	if cfg.Embedder != "ollama" {
		t.Errorf("embedder 未生效: %q", cfg.Embedder)
	}
}

// TestYAMLMissingFieldsKeepDefaults 是「先填默认值再 Unmarshal」方案的核心保障：
// 文件里没写的字段必须保持默认值，而不是被零值覆盖。
func TestYAMLMissingFieldsKeepDefaults(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, "http_addr: \":9999\"\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.VerifyTimeout != 300*time.Second {
		t.Errorf("未写 verify_timeout_sec 应保留默认 300s，实际 %s", cfg.VerifyTimeout)
	}
	if cfg.MaxIterations != 40 {
		t.Errorf("未写 max_iterations 应保留默认 40，实际 %d", cfg.MaxIterations)
	}
	if !cfg.Worker {
		t.Error("未写 worker 应保留默认 true")
	}
	if cfg.QueueName != "codebug.tasks" {
		t.Errorf("未写 queue_name 应保留默认值，实际 %q", cfg.QueueName)
	}
}

// TestYAMLExplicitZeroOverridesDefault 确认「显式写 0」和「没写」是两回事。
// 这两种语义如果分不清，用户写 retention_days: 0（永不清理）就会变成 90 天。
func TestYAMLExplicitZeroOverridesDefault(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, `
case_retention_days: 0
rate_limit_rpm: 0
worker: false
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.CaseRetentionDays != 0 {
		t.Errorf("显式写 0 应表示永不清理，实际 %d", cfg.CaseRetentionDays)
	}
	if cfg.RateLimitRPM != 0 {
		t.Errorf("显式写 0 应表示不限流，实际 %d", cfg.RateLimitRPM)
	}
	if cfg.Worker {
		t.Error("显式写 worker: false 应生效")
	}
}

// TestEnvOverridesYAML 确认优先级：环境变量 > config.yaml。
// 这是容器部署的基础，改配置不该重新打包镜像。
func TestEnvOverridesYAML(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, "http_addr: \":9999\"\nmax_workers: 7\n")

	t.Setenv("HTTP_ADDR", ":7777")
	t.Setenv("MAX_WORKERS", "9")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.HTTPAddr != ":7777" {
		t.Errorf("环境变量应覆盖 YAML，实际 %q", cfg.HTTPAddr)
	}
	if cfg.MaxWorkers != 9 {
		t.Errorf("环境变量应覆盖 YAML，实际 %d", cfg.MaxWorkers)
	}
}

// TestSecretsOnlyFromEnv 是安全底线：
// 即使有人把密钥写进配置文件，也不会被读进来——它们根本不在 fileConfig 里。
func TestSecretsOnlyFromEnv(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, `
openai_api_key: "leaked-in-yaml"
api_key: "leaked-in-yaml"
api_keys: "demo:leaked"
mysql_dsn: "root:leaked@tcp(x)/y"
rabbitmq_url: "amqp://leaked"
redis_password: "leaked"
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	for name, got := range map[string]string{
		"APIKey":        cfg.APIKey,
		"APIKeys":       cfg.APIKeys,
		"MySQLDSN":      cfg.MySQLDSN,
		"RabbitMQURL":   cfg.RabbitMQURL,
		"RedisPassword": cfg.RedisPassword,
	} {
		if got != "" {
			t.Errorf("%s 不该能从 YAML 读出来，实际 %q", name, got)
		}
	}

	// 走环境变量则正常生效
	t.Setenv("OPENAI_API_KEY", "from-env")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.APIKey != "from-env" {
		t.Errorf("环境变量应能提供密钥，实际 %q", cfg.APIKey)
	}
}

// TestExplicitMissingFileErrors 确认显式指定却不存在的配置文件会报错。
// 静默用默认值启动是部署事故的常见来源。
func TestExplicitMissingFileErrors(t *testing.T) {
	clearEnv(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	if _, err := Load(missing); err == nil {
		t.Fatal("显式指定不存在的配置文件应该报错")
	}

	t.Setenv("CONFIG_FILE", missing)
	if _, err := Load(); err == nil {
		t.Fatal("CONFIG_FILE 指向不存在的文件应该报错")
	}
}

// TestBadYAMLReturnsError 确认文件写坏了不会被静默忽略。
func TestBadYAMLReturnsError(t *testing.T) {
	clearEnv(t)
	path := writeYAML(t, "http_addr: [unclosed\n  bad: : :\n")

	if _, err := Load(path); err == nil {
		t.Fatal("非法 YAML 应该报错，而不是回落默认值")
	}
}
