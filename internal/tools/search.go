package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/schema"
)

type searchArgs struct {
	Pattern string `json:"pattern"`
	Glob    string `json:"glob"`
	Limit   int    `json:"limit"`
}

// newSearch 用正则做代码检索。
//
// 设计取舍：不上向量检索。代码定位的本质是符号精确匹配，
// 正则 + glob 的可控性和可解释性都高于 embedding 相似度，还省掉一套基础设施。
func newSearch(g guard) *baseTool {
	return &baseTool{
		name: "search",
		desc: "在工作目录内用正则搜索代码，返回 文件:行号: 内容。用于按报错信息、函数名、变量名定位问题。",
		params: map[string]*schema.ParameterInfo{
			"pattern": p(schema.String, "Go 正则表达式，例如 \"func .*Close\" 或报错里的关键标识符", true),
			"glob":    p(schema.String, "按路径通配过滤，例如 \"**/*.go\" 或 \"internal/**\"，留空表示不过滤", false),
			"limit":   p(schema.Integer, "最多返回多少条命中，默认 60", false),
		},
		run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var a searchArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			if strings.TrimSpace(a.Pattern) == "" {
				return "", fmt.Errorf("pattern 不能为空")
			}
			re, err := regexp.Compile(a.Pattern)
			if err != nil {
				return "", fmt.Errorf("正则非法: %w", err)
			}
			limit := a.Limit
			if limit <= 0 {
				limit = 60
			}
			var globRe *regexp.Regexp
			if a.Glob != "" {
				globRe = globToRegexp(a.Glob)
			}

			var sb strings.Builder
			hits := 0
			walkErr := walkFiles(g.root, func(p string, _ fs.DirEntry) error {
				if hits >= limit {
					return filepath.SkipAll
				}
				rel, err := filepath.Rel(g.root, p)
				if err != nil {
					return nil
				}
				rel = filepath.ToSlash(rel)
				if globRe != nil && !globRe.MatchString(rel) {
					return nil
				}
				data, err := os.ReadFile(p)
				if err != nil || bytes.IndexByte(data, 0) >= 0 {
					return nil // 读不了或是二进制，直接跳过
				}
				for i, line := range strings.Split(string(data), "\n") {
					if !re.MatchString(line) {
						continue
					}
					_, _ = fmt.Fprintf(&sb, "%s:%d: %s\n", rel, i+1, truncate(strings.TrimRight(line, "\r"), 240))
					hits++
					if hits >= limit {
						return filepath.SkipAll
					}
				}
				return nil
			})
			if walkErr != nil {
				return "", walkErr
			}
			if hits == 0 {
				return fmt.Sprintf("未找到匹配 %q 的内容，可换个关键标识符再试", a.Pattern), nil
			}
			return fmt.Sprintf("命中 %d 条：\n%s", hits, sb.String()), nil
		},
	}
}

// globToRegexp 把 glob 转成正则，支持 ** 跨目录与 * 单层匹配。
func globToRegexp(pattern string) *regexp.Regexp {
	var sb strings.Builder
	_, _ = sb.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++ // **/ 里的斜杠一起吃掉，让 **/x.go 能匹配 x.go
				}
				_, _ = sb.WriteString(".*")
			} else {
				_, _ = sb.WriteString("[^/]*")
			}
		case '?':
			_, _ = sb.WriteString("[^/]")
		case '.', '+', '(', ')', '|', '[', ']', '{', '}', '^', '$', '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
		default:
			sb.WriteByte(c)
		}
	}
	_, _ = sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	if err != nil {
		return regexp.MustCompile(`.*`)
	}
	return re
}
