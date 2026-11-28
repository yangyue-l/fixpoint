package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// fileConfig 是 config.yaml 的结构，与 Config 一一对应。
//
// 为什么不直接给 Config 加 yaml tag：
//  1. Config 里时间是 time.Duration，而配置文件里写 180 比写 180s 顺手；
//  2. 敏感字段（密钥、含密码的连接串）不该出现在 YAML 里，
//     用独立结构可以从类型层面保证「写进 YAML 也不会生效」。
//
// 默认值全部集中在这里（而不是 Config 的零值），
// 这样「默认值」只有一处定义，改的时候不会漏。
type fileConfig struct {
	// —— 服务 ——
	HTTPAddr          string `yaml:"http_addr"`
	Worker            bool   `yaml:"worker"`
	WorkerMetricsAddr string `yaml:"worker_metrics_addr"`
	InstanceID        string `yaml:"instance_id"`

	// —— 模型 ——
	BaseURL          string `yaml:"base_url"`
	Model            string `yaml:"model"`
	MaxIterations    int    `yaml:"max_iterations"`
	LLMTimeoutSec    int    `yaml:"llm_timeout_sec"`
	VerifyTimeoutSec int    `yaml:"verify_timeout_sec"`

	// —— 结果可信度与成本 ——
	MaxChangedFiles int     `yaml:"max_changed_files"`
	MaxChangedLines int     `yaml:"max_changed_lines"`
	RequireTests    bool    `yaml:"require_tests"`
	TokenBudget     int     `yaml:"token_budget"`
	PriceInputPerM  float64 `yaml:"price_input_per_m"`
	PriceOutputPerM float64 `yaml:"price_output_per_m"`

	// —— Redis（地址与密码是两回事：密码走 .env，地址写这里）——
	RedisAddr   string `yaml:"redis_addr"`
	RedisDB     int    `yaml:"redis_db"`
	RedisPrefix string `yaml:"redis_prefix"`

	// —— 队列与并发 ——
	MaxWorkers int    `yaml:"max_workers"`
	QueueName  string `yaml:"queue_name"`

	// —— 仓库锁 ——
	RepoLockTTLSec  int `yaml:"repo_lock_ttl_sec"`
	RepoLockWaitSec int `yaml:"repo_lock_wait_sec"`

	// —— SSE ——
	SSEPollSec int `yaml:"sse_poll_sec"`

	// —— 限流与并发上限 ——
	RateLimitRPM         int `yaml:"rate_limit_rpm"`
	TaskRateLimitRPM     int `yaml:"task_rate_limit_rpm"`
	MaxInflightPerCaller int `yaml:"max_inflight_per_caller"`

	// —— 案例召回 ——
	MilvusAddr        string  `yaml:"milvus_addr"`
	CaseCollection    string  `yaml:"case_collection"`
	CaseTopK          int     `yaml:"case_top_k"`
	CaseMinScore      float64 `yaml:"case_min_score"`
	EmbeddingDim      int     `yaml:"embedding_dim"`
	CaseRetentionDays int     `yaml:"case_retention_days"`
	CaseMaxCount      int     `yaml:"case_max_count"`
	Embedder          string  `yaml:"embedder"`
	OllamaURL         string  `yaml:"ollama_url"`
	EmbeddingModel    string  `yaml:"embedding_model"`

	// —— 日志 ——
	LogLevel  string `yaml:"log_level"`
	LogFormat string `yaml:"log_format"`
}

func defaultFileConfig() fileConfig {
	return fileConfig{
		HTTPAddr:          ":8787",
		Worker:            true,
		WorkerMetricsAddr: "",

		BaseURL:          "https://api.deepseek.com/v1",
		Model:            "deepseek-chat",
		MaxIterations:    40,
		LLMTimeoutSec:    180,
		VerifyTimeoutSec: 300,

		// 默认给一个宽松上限：正常修复 1~3 个文件、几十行就够，
		// 超过十个文件或四百行基本可以确定它没定位到问题。
		MaxChangedFiles: 10,
		MaxChangedLines: 400,
		RequireTests:    false,
		TokenBudget:     0,
		PriceInputPerM:  0,
		PriceOutputPerM: 0,

		RedisAddr:   "",
		RedisDB:     0,
		RedisPrefix: "codebug",

		MaxWorkers: 2,
		QueueName:  "codebug.tasks",

		RepoLockTTLSec:  90,
		RepoLockWaitSec: 180,
		SSEPollSec:      10,

		RateLimitRPM:         120,
		TaskRateLimitRPM:     10,
		MaxInflightPerCaller: 5,

		MilvusAddr:        "",
		CaseCollection:    "codebug_cases",
		CaseTopK:          3,
		CaseMinScore:      0,
		EmbeddingDim:      512,
		CaseRetentionDays: 90,
		CaseMaxCount:      5000,
		Embedder:          "hashing",
		OllamaURL:         "http://127.0.0.1:11434",
		EmbeddingModel:    "bge-m3",

		LogLevel:  "info",
		LogFormat: "json",
	}
}

// readFile 把 YAML 覆盖到已带默认值的 fc 上。
//
// 先填默认值再 Unmarshal 是关键：yaml 只会覆盖「文件里出现过的字段」，
// 没出现的保留默认值。反过来（先解析再补默认）就分不清
// 「没写」和「显式写了 false / 0」，而这两种语义完全不同。
func readFile(path string, fc *fileConfig) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	if err := yaml.Unmarshal(data, fc); err != nil {
		return fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	return nil
}

// toConfig 把文件结构转成运行期结构。敏感字段在这里留空，等待环境变量填充。
func (fc fileConfig) toConfig() Config {
	return Config{
		BaseURL:           fc.BaseURL,
		Model:             fc.Model,
		MaxIterations:     fc.MaxIterations,
		LLMTimeout:        time.Duration(fc.LLMTimeoutSec) * time.Second,
		VerifyTimeout:     time.Duration(fc.VerifyTimeoutSec) * time.Second,
		MaxChangedFiles:   fc.MaxChangedFiles,
		MaxChangedLines:   fc.MaxChangedLines,
		RequireTests:      fc.RequireTests,
		TokenBudget:       fc.TokenBudget,
		PriceInputPerM:    fc.PriceInputPerM,
		PriceOutputPerM:   fc.PriceOutputPerM,
		HTTPAddr:          fc.HTTPAddr,
		MaxWorkers:        fc.MaxWorkers,
		Worker:            fc.Worker,
		WorkerMetricsAddr: fc.WorkerMetricsAddr,
		InstanceID:        fc.InstanceID,

		RedisAddr:   fc.RedisAddr,
		RedisDB:     fc.RedisDB,
		RedisPrefix: fc.RedisPrefix,

		QueueName:       fc.QueueName,
		RepoLockTTL:     time.Duration(fc.RepoLockTTLSec) * time.Second,
		RepoLockWait:    time.Duration(fc.RepoLockWaitSec) * time.Second,
		SSEPollInterval: time.Duration(fc.SSEPollSec) * time.Second,

		RateLimitRPM:         fc.RateLimitRPM,
		TaskRateLimitRPM:     fc.TaskRateLimitRPM,
		MaxInflightPerCaller: fc.MaxInflightPerCaller,

		MilvusAddr:        fc.MilvusAddr,
		CaseCollection:    fc.CaseCollection,
		CaseTopK:          fc.CaseTopK,
		CaseMinScore:      fc.CaseMinScore,
		EmbeddingDim:      fc.EmbeddingDim,
		CaseRetentionDays: fc.CaseRetentionDays,
		CaseMaxCount:      fc.CaseMaxCount,
		Embedder:          fc.Embedder,
		OllamaURL:         fc.OllamaURL,
		EmbeddingModel:    fc.EmbeddingModel,

		LogLevel:  fc.LogLevel,
		LogFormat: fc.LogFormat,
	}
}
