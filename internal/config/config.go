// Package config 汇总运行期全部可调参数。
//
// 配置分两处，界线是「要不要提交」：
//
//	.env（密钥，不进仓库）        OPENAI_API_KEY / API_KEYS
//	config.yaml（本地实配，不进仓库）端口、超时、阈值，以及含密码的连接串
//	config_example.yaml（进仓库） 上面那份的模板，密码留占位符
//
// 加载顺序：内置默认值 → config.yaml → 环境变量。
// 环境变量排在最后是有意的：容器里改一个 REDIS_ADDR 就能覆盖镜像内置的 YAML，
// 不必为环境差异重新打包。反过来则会让「部署时改了配置却没生效」变成常态。
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrMissingAPIKey 表示没有配置模型密钥。
var ErrMissingAPIKey = errors.New("未设置 OPENAI_API_KEY")

// Config 是一次 agent 运行的全部外部输入。
//
// 凭据两组：模型密钥与调用方密钥只认环境变量；连接串（可能含密码）
// 允许写在本地配置文件里——那份文件在 .gitignore 中，仓库里只有模板。
type Config struct {
	// —— 凭据：环境变量优先，其次本地配置文件 ——

	APIKey        string // 模型密钥，只来自环境变量
	APIKeys       string // "name:secret[:rpm[:task_rpm]],..."；为空则关闭鉴权
	MySQLDSN      string // 为空则自动退化为内存存储
	RabbitMQURL   string // 为空则用进程内队列（重启会丢在跑的任务）
	RedisPassword string

	// —— 以下均可写在 config.yaml ——

	BaseURL       string        // OpenAI 兼容端点
	Model         string        // 模型名
	MaxIterations int           // ReAct 循环上限，防止死循环烧钱
	LLMTimeout    time.Duration // 单次模型调用超时
	VerifyTimeout time.Duration // 单次 go test 超时
	HTTPAddr      string        // HTTP 服务监听地址
	MaxWorkers    int           // 同时执行的 agent 数量上限

	// —— 结果的可信度守卫 ——

	// MaxChangedFiles / MaxChangedLines 限制单次补丁的规模，超了就判「不可信」。
	// 真实 bug 修复通常是 1~3 个文件、几十行；改上百行的补丁既没法 review，
	// 也大概率是模型没定位到问题、在到处试。0 表示不限制。
	MaxChangedFiles int
	MaxChangedLines int
	// RequireTests 表示「一个测试用例都没跑」时判为未通过。
	// 默认 false：很多仓库本来就没有测试，硬失败会让它一个都修不成；
	// 但这种「通过」只有编译级强度，报告里会单独标出来。
	RequireTests bool

	// —— 成本控制 ——

	// TokenBudget 是单次任务的 token 上限，0 表示不限。
	// 超了就收尾判未通过，而不是继续烧——「修不动还硬修」是最贵的失败方式。
	TokenBudget int
	// PriceInputPerM / PriceOutputPerM 是模型单价（元 / 百万 token），
	// 用来把用量折算成钱。0 表示不计价，只记量。
	PriceInputPerM  float64
	PriceOutputPerM float64

	// —— 多实例相关 ——

	RedisAddr   string // 为空则事件总线与锁都退化为进程内实现
	RedisDB     int
	RedisPrefix string // key / channel 前缀，多项目共用同一 Redis 时隔离用
	InstanceID  string // 实例标识，多实例排障时能看出事件是哪个实例发的

	RepoLockTTL     time.Duration // 仓库锁过期时间；看门狗按 TTL/3 自动续约
	RepoLockWait    time.Duration // 抢不到锁时最多排队等多久，超时则任务失败
	SSEPollInterval time.Duration // SSE 定时回查任务状态的间隔（Pub/Sub 无历史，需要兜底）

	// —— 任务派发 ——

	QueueName string // 主队列名，多项目共用同一 broker 时区分
	Worker    bool   // 本实例是否消费队列；纯 API 实例设为 false
	// WorkerMetricsAddr 是 worker 的指标监听地址，为空表示不监听。
	// worker 不接业务 HTTP，但没有指标就等于「跑在哪儿、处理了多少」全靠猜；
	// 单独一个只读端口，只暴露 /metrics 与 /healthz。
	WorkerMetricsAddr string

	// —— 限流与并发上限 ——

	// 每个调用方每分钟的通用请求上限；0 表示不限
	RateLimitRPM int
	// 提交任务（POST /tasks）的每分钟上限。单次任务要编译整个仓库，
	// 和读接口不是一个量级，所以单独一个桶。
	TaskRateLimitRPM int
	// 每个调用方同时在跑的任务上限（pending + running）。
	// 与限流互补：限流管入口速度，这个管同时在跑的量。0 表示不限。
	MaxInflightPerCaller int

	// —— 历史案例召回 ——

	MilvusAddr     string  // 为空则关闭案例库（不写也不读）
	CaseCollection string  // Milvus 集合名
	CaseTopK       int     // 每次召回几条
	CaseMinScore   float64 // 相似度阈值；0 表示用 embedder 的推荐值
	EmbeddingDim   int     // 哈希向量的维度（用真模型时不生效）
	// CaseRetentionDays 是案例保留天数，0 表示永不清理。
	// 案例只增不删会让集合无限长，而「三年前修的那个 bug」对今天的提示价值接近 0。
	CaseRetentionDays int
	// CaseMaxCount 是案例条数上限，超出后删最旧的，0 表示不限。
	// 保留期管「太老」，这个管「太多」——高频使用的实例三个月就能堆到几万条，
	// 而它们全都还没过期。池子变大不会让召回更准，只会更慢、噪声更多。
	CaseMaxCount int

	// Embedder 选向量实现：hashing（字符 n-gram，兜底）或 ollama（本地模型）
	Embedder string
	// 本地 Ollama 的地址与模型名，Embedder=ollama 时必填
	OllamaURL      string
	EmbeddingModel string

	// —— 日志与追踪 ——

	LogLevel  string // debug / info / warn / error
	LogFormat string // json（给采集端）或 text（本地人看）
}

// Load 读取配置。paths 为空时依次尝试 $CONFIG_FILE、config.yaml。
//
// 配置文件「不存在」与「存在但坏了」要区别对待：
//   - 默认查找没找到 config.yaml：不算错误，内置默认值能跑；
//   - 显式指定（参数或 CONFIG_FILE）却找不到：**必须报错**。
//     否则部署时写错路径，服务会带着默认值静默启动，排查起来极其费劲；
//   - 文件存在但解析失败：必须报错。
func Load(paths ...string) (Config, error) {
	fc := defaultFileConfig()

	path, explicit := resolveConfigPath(paths)
	switch {
	case path != "":
		if err := readFile(path, &fc); err != nil {
			return Config{}, err
		}
	case explicit:
		return Config{}, fmt.Errorf("指定的配置文件不存在: %s", strings.Join(paths, ", "))
	}

	cfg := fc.toConfig()
	applyEnv(&cfg)
	cfg.normalize()

	if cfg.InstanceID == "" {
		cfg.InstanceID = uuid.NewString()[:8]
	}
	return cfg, nil
}

// normalize 把越界的数值配置回落到默认值。
//
// 这些值不能留到运行时才发现：SSE 回查间隔为 0 会让 time.NewTicker panic，
// 仓库锁 TTL 为 0 会让每个任务都拿不到锁，验证超时为 0 会让所有验证立即超时。
// 只处理「非法值」——0 本身有意义的字段（等待时间、预算、配额、保留期）
// 保持原样，避免把「关闭」误改成「开启」。
func (c *Config) normalize() {
	def := defaultFileConfig().toConfig()

	if c.MaxIterations <= 0 {
		c.MaxIterations = def.MaxIterations
	}
	if c.LLMTimeout <= 0 {
		c.LLMTimeout = def.LLMTimeout
	}
	if c.VerifyTimeout <= 0 {
		c.VerifyTimeout = def.VerifyTimeout
	}
	if c.RepoLockTTL <= 0 {
		c.RepoLockTTL = def.RepoLockTTL
	}
	if c.RepoLockWait < 0 {
		c.RepoLockWait = 0
	}
	if c.SSEPollInterval <= 0 {
		c.SSEPollInterval = def.SSEPollInterval
	}
	if c.MaxWorkers <= 0 {
		c.MaxWorkers = def.MaxWorkers
	}
	if strings.TrimSpace(c.HTTPAddr) == "" {
		c.HTTPAddr = def.HTTPAddr
	}
	if strings.TrimSpace(c.QueueName) == "" {
		c.QueueName = def.QueueName
	}

	if c.RateLimitRPM < 0 {
		c.RateLimitRPM = 0
	}
	if c.TaskRateLimitRPM < 0 {
		c.TaskRateLimitRPM = 0
	}
	if c.MaxInflightPerCaller < 0 {
		c.MaxInflightPerCaller = 0
	}
	if c.TokenBudget < 0 {
		c.TokenBudget = 0
	}
	if c.MaxChangedFiles < 0 {
		c.MaxChangedFiles = 0
	}
	if c.MaxChangedLines < 0 {
		c.MaxChangedLines = 0
	}
	if c.PriceInputPerM < 0 {
		c.PriceInputPerM = 0
	}
	if c.PriceOutputPerM < 0 {
		c.PriceOutputPerM = 0
	}

	if c.CaseTopK <= 0 {
		c.CaseTopK = def.CaseTopK
	}
	if c.EmbeddingDim <= 0 {
		c.EmbeddingDim = def.EmbeddingDim
	}
	if c.CaseRetentionDays < 0 {
		c.CaseRetentionDays = 0
	}
	if c.CaseMaxCount < 0 {
		c.CaseMaxCount = 0
	}
	if c.CaseMinScore < 0 {
		c.CaseMinScore = 0
	}
	if c.CaseMinScore > 1 {
		c.CaseMinScore = 1
	}
	if c.RedisDB < 0 {
		c.RedisDB = 0
	}
}

// resolveConfigPath 返回配置文件路径，以及它是否是「显式指定」的。
func resolveConfigPath(paths []string) (path string, explicit bool) {
	if len(paths) > 0 {
		for _, p := range paths {
			if isFile(p) {
				return p, true
			}
		}
		return "", true
	}
	if p := os.Getenv("CONFIG_FILE"); p != "" {
		if isFile(p) {
			return p, true
		}
		return "", true
	}
	// 以项目根的 config/ 目录为准：config/config.yaml 是本地实配（不进仓库），
	// config/config_example.yaml 是模板。第二条覆盖从 cmd/xxx 里 go run 的情况；
	// 最后两条只是兼容「把 yaml 放在仓库根」的老习惯。
	// 位置不确定就用 CONFIG_FILE 指定。
	for _, p := range []string{
		"config/config.yaml", "config/config.yml",
		"../config/config.yaml", "../config/config.yml",
		"config.yaml", "config.yml",
	} {
		if isFile(p) {
			return p, false
		}
	}
	return "", false
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// applyEnv 用环境变量覆盖，凭据字段只能在这里被赋值。
func applyEnv(c *Config) {
	// 凭据：环境变量优先，其次本地配置文件。
	// APIKey / APIKeys 只认环境变量——它们不给 yaml 留口子。
	c.APIKey = env("OPENAI_API_KEY", "")
	c.APIKeys = env("API_KEYS", "")
	c.MySQLDSN = env("MYSQL_DSN", c.MySQLDSN)
	c.RabbitMQURL = env("RABBITMQ_URL", c.RabbitMQURL)
	c.RedisPassword = env("REDIS_PASSWORD", c.RedisPassword)

	// 非敏感项的覆盖，仅用于部署时临时改值
	c.BaseURL = env("OPENAI_BASE_URL", c.BaseURL)
	c.Model = env("OPENAI_MODEL", c.Model)
	c.MaxIterations = envInt("AGENT_MAX_ITERATIONS", c.MaxIterations)
	c.LLMTimeout = envDurationSec("AGENT_LLM_TIMEOUT_SEC", c.LLMTimeout)
	c.VerifyTimeout = envDurationSec("AGENT_VERIFY_TIMEOUT_SEC", c.VerifyTimeout)
	c.HTTPAddr = env("HTTP_ADDR", c.HTTPAddr)
	c.MaxWorkers = envInt("MAX_WORKERS", c.MaxWorkers)

	c.MaxChangedFiles = envIntAllowZero("MAX_CHANGED_FILES", c.MaxChangedFiles)
	c.MaxChangedLines = envIntAllowZero("MAX_CHANGED_LINES", c.MaxChangedLines)
	c.RequireTests = envBool("REQUIRE_TESTS", c.RequireTests)
	c.TokenBudget = envIntAllowZero("TOKEN_BUDGET", c.TokenBudget)
	c.PriceInputPerM = envFloat("PRICE_INPUT_PER_M", c.PriceInputPerM)
	c.PriceOutputPerM = envFloat("PRICE_OUTPUT_PER_M", c.PriceOutputPerM)

	c.RedisAddr = env("REDIS_ADDR", c.RedisAddr)
	c.RedisDB = envIntAllowZero("REDIS_DB", c.RedisDB)
	c.RedisPrefix = env("REDIS_PREFIX", c.RedisPrefix)
	c.InstanceID = env("INSTANCE_ID", c.InstanceID)

	c.RepoLockTTL = envDurationSec("REPO_LOCK_TTL_SEC", c.RepoLockTTL)
	c.RepoLockWait = envDurationSec("REPO_LOCK_WAIT_SEC", c.RepoLockWait)
	c.SSEPollInterval = envDurationSec("SSE_POLL_SEC", c.SSEPollInterval)

	c.QueueName = env("QUEUE_NAME", c.QueueName)
	c.Worker = envBool("WORKER", c.Worker)
	c.WorkerMetricsAddr = env("WORKER_METRICS_ADDR", c.WorkerMetricsAddr)

	c.RateLimitRPM = envIntAllowZero("RATE_LIMIT_RPM", c.RateLimitRPM)
	c.TaskRateLimitRPM = envIntAllowZero("TASK_RATE_LIMIT_RPM", c.TaskRateLimitRPM)
	c.MaxInflightPerCaller = envIntAllowZero("MAX_INFLIGHT_PER_CALLER", c.MaxInflightPerCaller)

	c.MilvusAddr = env("MILVUS_ADDR", c.MilvusAddr)
	c.CaseCollection = env("CASE_COLLECTION", c.CaseCollection)
	c.CaseTopK = envInt("CASE_TOP_K", c.CaseTopK)
	c.CaseMinScore = envFloat("CASE_MIN_SCORE", c.CaseMinScore)
	c.EmbeddingDim = envInt("EMBEDDING_DIM", c.EmbeddingDim)
	c.CaseRetentionDays = envIntAllowZero("CASE_RETENTION_DAYS", c.CaseRetentionDays)
	c.CaseMaxCount = envIntAllowZero("CASE_MAX_COUNT", c.CaseMaxCount)

	c.Embedder = env("EMBEDDER", c.Embedder)
	c.OllamaURL = env("OLLAMA_URL", c.OllamaURL)
	c.EmbeddingModel = env("EMBEDDING_MODEL", c.EmbeddingModel)

	c.LogLevel = env("LOG_LEVEL", c.LogLevel)
	c.LogFormat = env("LOG_FORMAT", c.LogFormat)
}

// CasesEnabled 表示是否启用历史案例召回。
func (c Config) CasesEnabled() bool { return c.MilvusAddr != "" }

// RedisEnabled 表示是否配置了 Redis（决定事件总线与锁用哪种实现）。
func (c Config) RedisEnabled() bool { return c.RedisAddr != "" }

// Validate 只校验真正必需的项，缺 key 就没法跑，早失败早报错。
func (c Config) Validate() error {
	if c.APIKey == "" {
		return ErrMissingAPIKey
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

// envDurationSec 读取以秒为单位的时长，非法输入回落默认值。
func envDurationSec(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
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
