// Package config 汇总运行期全部可调参数。
// 全部来自环境变量，不引入配置文件，避免一个玩具项目先长出配置解析层。
package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Config 是一次 agent 运行的全部外部输入。
type Config struct {
	BaseURL       string        // OpenAI 兼容端点
	APIKey        string        // 模型密钥
	Model         string        // 模型名
	MaxIterations int           // ReAct 循环上限，防止死循环烧钱
	LLMTimeout    time.Duration // 单次模型调用超时
	VerifyTimeout time.Duration // 单次 go test 超时
	HTTPAddr      string        // HTTP 服务监听地址
	MySQLDSN      string        // 为空则自动退化为内存存储
	MaxWorkers    int           // 同时执行的 agent 数量上限

	// —— 二期：多实例相关 ——

	RedisAddr     string // 为空则事件总线与锁都退化为进程内实现
	RedisPassword string
	RedisDB       int
	RedisPrefix   string // key / channel 前缀，多项目共用同一 Redis 时隔离用
	InstanceID    string // 实例标识，多实例排障时能看出事件是哪个实例发的

	RepoLockTTL     time.Duration // 仓库锁过期时间；看门狗按 TTL/3 自动续约
	RepoLockWait    time.Duration // 抢不到锁时最多排队等多久，超时则任务失败
	SSEPollInterval time.Duration // SSE 定时回查任务状态的间隔（Pub/Sub 无历史，需要兜底）

	// —— 三期：任务派发 ——

	RabbitMQURL string // 为空则用进程内队列（重启会丢在跑的任务）
	QueueName   string // 主队列名，多项目共用同一 broker 时区分
	Worker      bool   // 本实例是否消费队列；纯 API 实例设为 false
	// WorkerMetricsAddr 是 worker 的指标监听地址，为空表示不监听。
	// worker 不接业务 HTTP，但没有指标就等于「跑在哪儿、处理了多少」全靠猜；
	// 单独一个只读端口，只暴露 /metrics 与 /healthz。
	WorkerMetricsAddr string

	// —— 四期：鉴权与限流 ——

	APIKeys string // "name:secret[:rpm[:task_rpm]],..."；为空则关闭鉴权
	// 每个调用方每分钟的通用请求上限；0 表示不限
	RateLimitRPM int
	// 提交任务（POST /tasks）的每分钟上限。单次任务要编译整个仓库，
	// 和读接口不是一个量级，所以单独一个桶。
	TaskRateLimitRPM int
	// 每个调用方同时在跑的任务上限（pending + running）。
	// 与限流互补：限流管入口速度，这个管同时在跑的量。0 表示不限。
	MaxInflightPerCaller int

	// —— 五期：历史案例召回 ——

	MilvusAddr     string  // 为空则关闭案例库（不写也不读）
	CaseCollection string  // Milvus 集合名
	CaseTopK       int     // 每次召回几条
	CaseMinScore   float64 // 相似度阈值；0 表示用 embedder 的推荐值
	EmbeddingDim   int     // 哈希向量的维度（用真模型时不生效）
	// CaseRetentionDays 是案例保留天数，0 表示永不清理。
	// 案例只增不删会让集合无限长，而「三年前修的那个 bug」对今天的提示价值接近 0。
	CaseRetentionDays int

	// Embedder 选向量实现：hashing（字符 n-gram，兜底）或 ollama（本地模型）
	Embedder string
	// 本地 Ollama 的地址与模型名，Embedder=ollama 时必填
	OllamaURL      string
	EmbeddingModel string

	// —— 十期：日志与追踪 ——

	LogLevel  string // debug / info / warn / error
	LogFormat string // json（给采集端）或 text（本地人看）
}

// Load 从环境变量读取配置，缺省值面向 DeepSeek（OpenAI 兼容协议）。
func Load() Config {
	return Config{
		BaseURL:       env("OPENAI_BASE_URL", "https://api.deepseek.com/v1"),
		APIKey:        env("OPENAI_API_KEY", ""),
		Model:         env("OPENAI_MODEL", "deepseek-chat"),
		MaxIterations: envInt("AGENT_MAX_ITERATIONS", 40),
		LLMTimeout:    time.Duration(envInt("AGENT_LLM_TIMEOUT_SEC", 180)) * time.Second,
		VerifyTimeout: time.Duration(envInt("AGENT_VERIFY_TIMEOUT_SEC", 300)) * time.Second,
		HTTPAddr:      env("HTTP_ADDR", ":8787"),
		MySQLDSN:      env("MYSQL_DSN", ""),
		MaxWorkers:    envInt("MAX_WORKERS", 2),

		RedisAddr:     env("REDIS_ADDR", ""),
		RedisPassword: env("REDIS_PASSWORD", ""),
		RedisDB:       envIntAllowZero("REDIS_DB", 0),
		RedisPrefix:   env("REDIS_PREFIX", "codebug"),
		InstanceID:    env("INSTANCE_ID", uuid.NewString()[:8]),

		RepoLockTTL:     time.Duration(envInt("REPO_LOCK_TTL_SEC", 90)) * time.Second,
		RepoLockWait:    time.Duration(envIntAllowZero("REPO_LOCK_WAIT_SEC", 180)) * time.Second,
		SSEPollInterval: time.Duration(envInt("SSE_POLL_SEC", 10)) * time.Second,

		RabbitMQURL: env("RABBITMQ_URL", ""),
		QueueName:   env("QUEUE_NAME", "codebug.tasks"),
		Worker:      envBool("WORKER", true),
		// 默认不监听：同一台机器上起多个 worker 会抢端口，
		// 要不要暴露指标由部署方式决定
		WorkerMetricsAddr: env("WORKER_METRICS_ADDR", ""),

		APIKeys:              env("API_KEYS", ""),
		RateLimitRPM:         envIntAllowZero("RATE_LIMIT_RPM", 120),
		TaskRateLimitRPM:     envIntAllowZero("TASK_RATE_LIMIT_RPM", 10),
		MaxInflightPerCaller: envIntAllowZero("MAX_INFLIGHT_PER_CALLER", 5),

		MilvusAddr:     env("MILVUS_ADDR", ""),
		CaseCollection: env("CASE_COLLECTION", "codebug_cases"),
		CaseTopK:       envInt("CASE_TOP_K", 3),
		CaseMinScore:   envFloat("CASE_MIN_SCORE", 0),
		EmbeddingDim:   envInt("EMBEDDING_DIM", 512),
		// 默认保留 90 天：够覆盖「最近在改的那些模块」，又不至于让集合无限长
		CaseRetentionDays: envIntAllowZero("CASE_RETENTION_DAYS", 90),

		Embedder:       env("EMBEDDER", "hashing"),
		OllamaURL:      env("OLLAMA_URL", "http://127.0.0.1:11434"),
		EmbeddingModel: env("EMBEDDING_MODEL", "bge-m3"),

		// 默认 JSON：这个项目天生是多实例的，日志最终要被采集端按字段过滤，
		// 本地调试想要人读的格式就设 LOG_FORMAT=text
		LogLevel:  env("LOG_LEVEL", "info"),
		LogFormat: env("LOG_FORMAT", "json"),
	}
}

// CasesEnabled 表示是否启用历史案例召回。
func (c Config) CasesEnabled() bool { return c.MilvusAddr != "" }

// RedisEnabled 表示是否配置了 Redis（决定事件总线与锁用哪种实现）。
func (c Config) RedisEnabled() bool { return c.RedisAddr != "" }

// Validate 只校验真正必需的项，缺 key 就没法跑，早失败早报错。
func (c Config) Validate() error {
	if c.APIKey == "" {
		return os.ErrInvalid
	}
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// envIntAllowZero 用于 0 本身是合法取值的项（如 RedisDB、等待 0 秒=不等待）。
func envIntAllowZero(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// envBool 只认明确写出的真值，写错就当 false 太危险，
// 所以非法输入回落默认值并保持默认行为。
func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// envFloat 用于相似度阈值这类小数配置。
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}
