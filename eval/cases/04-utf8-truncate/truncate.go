package text

// Truncate 把字符串截断到最多 n 个字符。
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
