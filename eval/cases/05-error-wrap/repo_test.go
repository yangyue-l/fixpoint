package repo

import (
	"errors"
	"testing"
)

func TestLoadWrapsNotFound(t *testing.T) {
	err := Load(0)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("应当能用 errors.Is 判断为 ErrNotFound，实际 %v", err)
	}
}

func TestLoadOK(t *testing.T) {
	if err := Load(1); err != nil {
		t.Fatalf("正常 ID 不应报错，实际 %v", err)
	}
}
