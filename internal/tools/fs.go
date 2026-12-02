package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudwego/eino/schema"
)

const maxReadBytes = 60 * 1024

type readFileArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

// newReadFile 读取文件并带行号返回。
// 带行号是刻意的：模型后续 edit 时要靠行号定位，raw 内容无法对齐。
func newReadFile(g guard) *baseTool {
	return &baseTool{
		name: "read_file",
		desc: "读取工作目录内某个文件的文本内容，返回带行号的结果。大文件请配合 offset/limit 分段读取。",
		params: map[string]*schema.ParameterInfo{
			"path":   p(schema.String, "相对工作目录的文件路径，例如 internal/foo/bar.go", true),
			"offset": p(schema.Integer, "从第几行开始读，1 表示第一行，默认 1", false),
			"limit":  p(schema.Integer, "最多读多少行，默认 400", false),
		},
		run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var a readFileArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			abs, err := g.resolve(a.Path)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				return "", fmt.Errorf("读取失败: %w", err)
			}
			if len(data) > maxReadBytes && a.Limit == 0 && a.Offset == 0 {
				return truncate(string(data), maxReadBytes), nil
			}
			lines := strings.Split(string(data), "\n")
			offset := max(a.Offset, 1)
			limit := a.Limit
			if limit <= 0 {
				limit = 400
			}
			if offset > len(lines) {
				return fmt.Sprintf("文件共 %d 行，offset=%d 超出范围", len(lines), offset), nil
			}
			end := min(offset-1+limit, len(lines))
			var sb strings.Builder
			_, _ = fmt.Fprintf(&sb, "%s（共 %d 行，展示 %d-%d）\n", g.rel(abs), len(lines), offset, end)
			for i := offset - 1; i < end; i++ {
				_, _ = fmt.Fprintf(&sb, "%6d\t%s\n", i+1, lines[i])
			}
			return sb.String(), nil
		},
	}
}

type editFileArgs struct {
	Path      string `json:"path"`
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
}

// newEditFile 用 old/new 字符串替换来做最小改动。
// 刻意不支持「整文件重写」：整文件写入会让模型顺手改动无关代码，
// 让 diff 变得无法 review，这是自动改代码里最常见的事故来源。
func newEditFile(g guard, allowTestEdit bool) *baseTool {
	return &baseTool{
		name: "edit_file",
		desc: "对文件做精确替换：old_string 必须在文件中唯一出现，会被替换为 new_string。请提供足够上下文以保证唯一性。",
		params: map[string]*schema.ParameterInfo{
			"path":       p(schema.String, "相对工作目录的文件路径", true),
			"old_string": p(schema.String, "要被替换的原文，必须与文件内容完全一致（含缩进）且全局唯一", true),
			"new_string": p(schema.String, "替换后的内容，允许为空字符串表示删除", true),
		},
		run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var a editFileArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			if a.OldString == "" {
				return "", fmt.Errorf("old_string 不能为空")
			}
			abs, err := g.resolve(a.Path)
			if err != nil {
				return "", err
			}
			// 防作弊：改测试让它变绿是最省事的作弊方式，默认直接拒绝
			if !allowTestEdit && strings.HasSuffix(abs, "_test.go") {
				return "", fmt.Errorf("禁止修改测试文件 %s：修改测试会让验证失去意义。请改业务代码本身", g.rel(abs))
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				return "", fmt.Errorf("读取失败: %w", err)
			}
			content := string(data)

			oldStr, newStr := a.OldString, a.NewString
			n := strings.Count(content, oldStr)
			// Windows 仓库常被 git 转成 CRLF，而模型给的 old_string 是 LF 风格。
			// 不兼容这一层会表现为「明明看得见却匹配不上」，是纯环境噪音，
			// 会白白烧掉好几轮交互，所以在工具层做换行风格对齐。
			if n == 0 && strings.Contains(content, "\r\n") && !strings.Contains(oldStr, "\r\n") {
				if alt := strings.ReplaceAll(oldStr, "\n", "\r\n"); strings.Count(content, alt) > 0 {
					oldStr = alt
					newStr = strings.ReplaceAll(newStr, "\n", "\r\n")
					n = strings.Count(content, oldStr)
				}
			}

			switch {
			case n == 0:
				return g.hintNotFound(abs, content, a.OldString), nil
			case n > 1:
				return "", fmt.Errorf("old_string 在 %s 中出现 %d 次，无法确定改哪一处，请补充更多上下文使其唯一", g.rel(abs), n)
			}
			updated := strings.Replace(content, oldStr, newStr, 1)
			if err := os.WriteFile(abs, []byte(updated), 0o644); err != nil {
				return "", fmt.Errorf("写入失败: %w", err)
			}
			return fmt.Sprintf("已修改 %s（%d 字节 → %d 字节）。请调用 run_cmd 执行验证。",
				g.rel(abs), len(content), len(updated)), nil
		},
	}
}

// hintNotFound 在替换失败时给出线索：定位 old_string 首行在文件中的位置。
// 没有这个提示，模型会盲目重试同样的参数，几轮就把上下文烧光。
func (g guard) hintNotFound(abs, content, oldString string) string {
	first := strings.SplitN(strings.TrimSpace(oldString), "\n", 2)[0]
	lines := strings.Split(content, "\n")
	var hits []string
	for i, l := range lines {
		if strings.Contains(l, strings.TrimSpace(first)) {
			hits = append(hits, fmt.Sprintf("第 %d 行: %s", i+1, strings.TrimRight(l, "\r")))
			if len(hits) >= 5 {
				break
			}
		}
	}
	if len(hits) == 0 {
		return fmt.Sprintf("在 %s 中未找到 old_string，且首行也没有相似内容。请先 read_file 确认实际代码。", g.rel(abs))
	}
	return fmt.Sprintf("old_string 未精确匹配（可能是缩进或换行差异）。%s 中相似位置：\n%s\n请 read_file 核对后重试。",
		g.rel(abs), strings.Join(hits, "\n"))
}

type listDirArgs struct {
	Path string `json:"path"`
}

// newListDir 列出目录，默认跳过 .git 等噪音目录。
func newListDir(g guard) *baseTool {
	return &baseTool{
		name: "list_dir",
		desc: "列出工作目录内某个目录下的文件与子目录，用于建立项目结构认知。",
		params: map[string]*schema.ParameterInfo{
			"path": p(schema.String, "相对工作目录的目录路径，根目录传 \".\"", true),
		},
		run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var a listDirArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			if a.Path == "" {
				a.Path = "."
			}
			abs, err := g.resolve(a.Path)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(abs)
			if err != nil {
				return "", fmt.Errorf("读取目录失败: %w", err)
			}
			var dirs, files []string
			for _, e := range entries {
				name := e.Name()
				if name == ".git" || name == "node_modules" {
					continue
				}
				if e.IsDir() {
					dirs = append(dirs, name+"/")
				} else {
					files = append(files, name)
				}
			}
			sort.Strings(dirs)
			sort.Strings(files)
			all := append(dirs, files...)
			return fmt.Sprintf("%s（%d 项）\n%s", g.rel(abs), len(all), strings.Join(all, "\n")), nil
		},
	}
}

// walkGoFiles 是 search 与后续工具共用的遍历器，统一跳过噪音目录。
func walkFiles(root string, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		return fn(path, d)
	})
}
