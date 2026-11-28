package stats

import "testing"

func TestAvgNormal(t *testing.T) {
	if got := Avg([]int{1, 2, 3}); got != 2 {
		t.Fatalf("平均值应为 2，实际 %v", got)
	}
}

func TestAvgEmpty(t *testing.T) {
	if got := Avg(nil); got != 0 {
		t.Fatalf("空列表的平均值应为 0，实际 %v", got)
	}
}
