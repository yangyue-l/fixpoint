package repo

import (
	"errors"
	"fmt"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("not found")

// Load 按 ID 读取记录，记录不存在时返回 ErrNotFound。
func Load(id int) error {
	if id <= 0 {
		return fmt.Errorf("加载记录 %d 失败: %v", id, ErrNotFound)
	}
	return nil
}
