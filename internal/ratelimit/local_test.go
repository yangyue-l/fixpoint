package ratelimit

import (
	"context"
	"testing"
	"time"
)

// TestLocalBurstThenDeny 覆盖令牌桶的核心行为：
// 允许有界突发，突发用完就拒绝，并给出建议等待时长。
//
// 用 600 rpm（每秒补 10 个）是为了让「补一个令牌」只要 100ms，
// 单测不用等好几秒。
func TestLocalBurstThenDeny(t *testing.T) {
	l := NewLocal()
	ctx := context.Background()
	const limit = 600

	for i := 0; i < limit; i++ {
		ok, _, err := l.Allow(ctx, "task:svc-a", limit)
		if err != nil {
			t.Fatalf("第 %d 次报错: %v", i+1, err)
		}
		if !ok {
			t.Fatalf("第 %d 次就被限流了，容量应该是 %d", i+1, limit)
		}
	}

	ok, wait, err := l.Allow(ctx, "task:svc-a", limit)
	if err != nil {
		t.Fatalf("报错: %v", err)
	}
	if ok {
		t.Fatal("突发用完后应该拒绝")
	}
	if wait <= 0 || wait > 500*time.Millisecond {
		t.Fatalf("建议等待时长不合理: %s", wait)
	}

	// 等一个令牌补回来就该放行
	time.Sleep(wait + 20*time.Millisecond)
	if ok, _, _ := l.Allow(ctx, "task:svc-a", limit); !ok {
		t.Fatal("等待之后应该放行")
	}
}

// TestLocalKeysIndependent 确认不同调用方的桶互不影响——
// 否则一个客户端把配额打满，别人全被连坐。
func TestLocalKeysIndependent(t *testing.T) {
	l := NewLocal()
	ctx := context.Background()
	const limit = 5

	for i := 0; i < limit; i++ {
		if ok, _, _ := l.Allow(ctx, "task:svc-a", limit); !ok {
			t.Fatalf("svc-a 第 %d 次就被限流", i+1)
		}
	}
	if ok, _, _ := l.Allow(ctx, "task:svc-a", limit); ok {
		t.Fatal("svc-a 应该被限流")
	}
	if ok, _, _ := l.Allow(ctx, "task:svc-b", limit); !ok {
		t.Fatal("svc-b 不该被 svc-a 连坐")
	}
}

// TestLocalScopesIndependent 确认通用桶和提交桶分开算。
func TestLocalScopesIndependent(t *testing.T) {
	l := NewLocal()
	ctx := context.Background()
	const limit = 3

	for i := 0; i < limit; i++ {
		if ok, _, _ := l.Allow(ctx, "task:svc-a", limit); !ok {
			t.Fatalf("提交桶第 %d 次就被限流", i+1)
		}
	}
	if ok, _, _ := l.Allow(ctx, "task:svc-a", limit); ok {
		t.Fatal("提交桶应该满了")
	}
	if ok, _, _ := l.Allow(ctx, "api:svc-a", limit); !ok {
		t.Fatal("通用桶不该被提交桶连坐")
	}
}

// TestLocalUnlimited 确认配额 <= 0 表示不限流。
func TestLocalUnlimited(t *testing.T) {
	l := NewLocal()
	ctx := context.Background()
	for i := 0; i < 1000; i++ {
		if ok, _, _ := l.Allow(ctx, "api:x", 0); !ok {
			t.Fatalf("配额为 0 时不该限流（第 %d 次被拒）", i+1)
		}
	}
}

// TestLocalMode 确认 Mode 用于启动日志与 /healthz。
func TestLocalMode(t *testing.T) {
	if got := NewLocal().Mode(); got != "local" {
		t.Fatalf("Mode() = %q", got)
	}
}
