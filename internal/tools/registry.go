package tools

import (
	"github.com/cloudwego/eino/components/tool"
)

// Options 控制工具集的裁剪。
type Options struct {
	// AllowTestEdit 默认 false：允许 agent 改测试文件等于允许它作弊。
	// 只在「测试本身就是 bug」的少量场景下才打开。
	AllowTestEdit bool
}

// Build 组装 agent 的完整工具集。
// 顺序无关紧要，模型看到的是 schema 列表；但保持稳定顺序有助于 prompt 命中缓存。
func Build(root string, opts Options) []tool.BaseTool {
	g := guard{root: root}
	return []tool.BaseTool{
		newListDir(g),
		newReadFile(g),
		newSearch(g),
		newEditFile(g, opts.AllowTestEdit),
		newRunCmd(g),
	}
}
