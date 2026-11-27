package config

import (
	"bufio"
	"os"
	"strings"
)

// LoadDotEnv 从 .env 读取键值并填充环境变量，返回实际读取的文件路径（没读到返回空）。
//
// 为什么自己写而不引 godotenv：解析规则就这几行，多一个依赖不值得。
//
// 两条规则，都是为了防止「本地配置偷偷覆盖线上」：
//   - 已经存在的环境变量不覆盖，真实环境永远优先。
//   - 文件不存在就静默跳过，不报错。
//
// 密钥只放 .env，且 .env 在 .gitignore 里——绝不写进仓库和文档。
//
// 这里刻意不打印「已加载 N 项」：它发生在日志装配（logging.Setup）之前，
// 打了就是一行纯文本混进 JSON 日志流里，采集端按行解析时会报错。
// 调用方在装配完日志之后自己打一行即可。
func LoadDotEnv(paths ...string) string {
	if len(paths) == 0 {
		paths = []string{".env"}
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, val, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.TrimSpace(key)
			val = strings.Trim(strings.TrimSpace(val), `"'`)
			if key == "" || os.Getenv(key) != "" {
				continue
			}
			_ = os.Setenv(key, val)
		}
		_ = f.Close()
		return p
	}
	return ""
}
