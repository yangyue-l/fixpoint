// Package textutil 提供按字节上限截断、但不切断 UTF-8 字符的公共实现。
//
// 工具输出、事件内容和案例字段都会按字节数限长。直接 s[:max] 可能把
// 中文或 emoji 切成两半，产出非法 UTF-8——这段内容会原样发给模型、
// 写进事件表、进 SSE，乱码既浪费 token 也可能被当成代码。
package textutil

import "unicode/utf8"

// Cut 把 s 截到最多 max 字节，并保证结果以完整 UTF-8 字符结尾。
//
// max <= 0 返回空串；max 落在多字节字符中间时往回退到该字符的起始字节。
// 不负责追加「已截断」提示，调用方按各自语境拼接。
func Cut(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
