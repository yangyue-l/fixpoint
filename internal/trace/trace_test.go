package trace

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// TestParseTraceParent 覆盖 W3C 格式的合法与非法输入。
//
// 校验从严是刻意的：宽松解析会让脏 ID 一路传到日志里，
// 最后按 trace_id 聚不起来，还查不出为什么。
func TestParseTraceParent(t *testing.T) {
	const good = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	ids, ok := ParseTraceParent(good)
	if !ok {
		t.Fatal("合法 traceparent 应该解析成功")
	}
	if ids.Trace != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id 解析不对: %s", ids.Trace)
	}
	if ids.Parent != "00f067aa0ba902b7" {
		t.Fatalf("span id 解析不对: %s", ids.Parent)
	}

	bad := map[string]string{
		"空":           "",
		"段数不对":        "00-abc-def",
		"版本不支持":       "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"trace 长度错":   "00-4bf92f3577b34da6a3ce929d0e0e47-00f067aa0ba902b7-01",
		"trace 非十六进制": "00-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz-00f067aa0ba902b7-01",
		"span 全零":     "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"trace 全零":    "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"标志位长度错":      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-1",
	}
	for name, raw := range bad {
		if _, ok := ParseTraceParent(raw); ok {
			t.Errorf("%s 不该解析成功: %q", name, raw)
		}
	}
}

// TestContinueKeepsTrace 确认接上上游链路时 trace_id 不变、span_id 换新。
// 这正是「一次请求跨三个进程还能串起来」的原理。
func TestContinueKeepsTrace(t *testing.T) {
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	ctx, out := Continue(context.Background(), parent)
	ids, ok := FromContext(ctx)
	if !ok {
		t.Fatal("context 里应该有追踪 ID")
	}
	if ids.Trace != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id 应沿用上游，实际 %s", ids.Trace)
	}
	if ids.Span == "00f067aa0ba902b7" || len(ids.Span) != 16 {
		t.Fatalf("span_id 应该是新的 16 位，实际 %s", ids.Span)
	}
	if ids.Parent != "00f067aa0ba902b7" {
		t.Fatalf("parent 应记下上游 span，实际 %s", ids.Parent)
	}
	if !strings.HasPrefix(out, "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
		t.Fatalf("传给下游的 traceparent 不对: %s", out)
	}

	// 回环：自己产出的 traceparent 必须能被自己解析
	back, ok := ParseTraceParent(out)
	if !ok || back.Trace != ids.Trace {
		t.Fatalf("自己生成的 traceparent 解析不回来: %s", out)
	}
}

// TestContinueWithGarbageStartsNewTrace 确认乱传的头不会让请求失败。
func TestContinueWithGarbageStartsNewTrace(t *testing.T) {
	ctx, out := Continue(context.Background(), "不是 traceparent")
	ids, ok := FromContext(ctx)
	if !ok {
		t.Fatal("解析失败时也应该新开一条链路")
	}
	if len(ids.Trace) != 32 {
		t.Fatalf("新 trace_id 应该是 32 位，实际 %s", ids.Trace)
	}
	if !strings.HasPrefix(out, "00-"+ids.Trace+"-") {
		t.Fatalf("输出应与新链路一致: %s", out)
	}
}

// TestStartCreatesChildSpan 确认 span 挂在当前链路下，parent 指向上一步。
func TestStartCreatesChildSpan(t *testing.T) {
	ctx, _ := Continue(context.Background(), "")
	parent, _ := FromContext(ctx)

	ctx2, span := Start(ctx, "task.fix")
	child, ok := FromContext(ctx2)
	if !ok {
		t.Fatal("span 的 context 里应该有 ID")
	}
	if child.Trace != parent.Trace {
		t.Fatal("子 span 必须属于同一条链路")
	}
	if child.Parent != parent.Span {
		t.Fatalf("parent 应指向上一步: %s vs %s", child.Parent, parent.Span)
	}
	if child.Span == parent.Span {
		t.Fatal("子 span 应有新的 span_id")
	}
	_ = span
}

// TestSpanEndLogs 确认 span 结束时打出一行带耗时与业务字段的日志。
func TestSpanEndLogs(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	ctx, _ := Continue(context.Background(), "")
	_, span := Start(ctx, "task.fix")
	span.End("status", "succeeded", "steps", 6)

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("span 日志不是合法 JSON: %v\n%s", err, buf.String())
	}
	if rec["msg"] != "span.end" || rec["span"] != "task.fix" {
		t.Fatalf("span 日志字段不对: %v", rec)
	}
	for _, k := range []string{"trace_id", "span_id", "duration_ms", "status", "steps"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("span 日志缺少字段 %s: %v", k, rec)
		}
	}
}

// TestNilSpanEnd 确认空 span 调用 End 不会 panic（调用方可能没拿到 span）。
func TestNilSpanEnd(t *testing.T) {
	var s *Span
	s.End() // 不 panic 即通过
}
