// Package tools 实现 agent 的全部能力边界。
//
// 设计取舍：工具数量刻意压到 5 个。工具越多，模型选错的概率越高，
// 而改 bug 这件事只需要「看、搜、改、跑」四种动作。
// 所有工具共用一个 guard，路径越界在工具层就被拒绝，不依赖模型自觉。
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"github.com/liu/fixpoint/internal/textutil"
)

// guard 把一切路径限制在作业目录内。
type guard struct {
	root string
}

// resolve 把相对路径转为绝对路径，并拒绝任何逃出 root 的写法。
func (g guard) resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("path 不能为空")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(g.root, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("解析路径失败: %w", err)
	}
	rel, err := filepath.Rel(g.root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径非法：只允许操作工作目录内的文件（%s）", p)
	}
	return abs, nil
}

// rel 返回相对作业目录的路径，用于输出更短的提示。
func (g guard) rel(abs string) string {
	if r, err := filepath.Rel(g.root, abs); err == nil {
		return filepath.ToSlash(r)
	}
	return abs
}

// baseTool 把「名称 + 描述 + 参数 schema + 执行函数」收敛成一个结构。
// 新增工具只需构造它，不必为每个工具重复实现 Info / InvokableRun。
type baseTool struct {
	name   string
	desc   string
	params map[string]*schema.ParameterInfo
	run    func(ctx context.Context, raw json.RawMessage) (string, error)
}

// Info 向模型声明工具签名。
func (b *baseTool) Info(context.Context) (*schema.ToolInfo, error) {
	p := b.params
	if p == nil {
		p = map[string]*schema.ParameterInfo{}
	}
	return &schema.ToolInfo{
		Name:        b.name,
		Desc:        b.desc,
		ParamsOneOf: schema.NewParamsOneOfByParams(p),
	}, nil
}

// InvokableRun 实现 tool.InvokableTool。
func (b *baseTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	if strings.TrimSpace(argumentsInJSON) == "" {
		argumentsInJSON = "{}"
	}
	return b.run(ctx, json.RawMessage(argumentsInJSON))
}

// p 是参数声明的小工具，省掉大量重复结构体字面量。
func p(t schema.DataType, desc string, required bool) *schema.ParameterInfo {
	return &schema.ParameterInfo{Type: t, Desc: desc, Required: required}
}

// truncate 统一截断过长的工具输出，避免单次读取就把上下文撑爆。
// 按字节限长但保证不切断 UTF-8 字符——中文注释、中文报错被切坏后
// 会以乱码形式发给模型并落进事件表。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return textutil.Cut(s, max) + fmt.Sprintf("\n...（输出已截断，原始长度 %d 字节）", len(s))
}
