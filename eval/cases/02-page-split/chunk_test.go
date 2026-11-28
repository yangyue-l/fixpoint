package chunk

import "testing"

func TestSplitEvenly(t *testing.T) {
	got := Split([]int{1, 2, 3, 4}, 2)
	if len(got) != 2 {
		t.Fatalf("4 个元素按每页 2 个切分应得 2 页，实际 %d 页: %v", len(got), got)
	}
}

func TestSplitRemainder(t *testing.T) {
	got := Split([]int{1, 2, 3}, 2)
	if len(got) != 2 || len(got[1]) != 1 {
		t.Fatalf("3 个元素按每页 2 个切分应为 [2 个, 1 个]，实际 %v", got)
	}
}
