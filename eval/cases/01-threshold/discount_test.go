package discount

import "testing"

func TestFinalAtThreshold(t *testing.T) {
	if got := Final(200); got != 170 {
		t.Fatalf("满 200 应减 30，实际 %.0f", got)
	}
}

func TestFinalBelowThreshold(t *testing.T) {
	if got := Final(199); got != 199 {
		t.Fatalf("未满 200 不应减，实际 %.0f", got)
	}
}
