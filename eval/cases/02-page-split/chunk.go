package chunk

// Split 把列表按每页 size 个切分，最后一页可以不满。
func Split(items []int, size int) [][]int {
	var out [][]int
	for i := 0; i <= len(items); i += size {
		end := i + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[i:end])
	}
	return out
}
