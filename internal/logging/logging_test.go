package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"testing"

	"github.com/liu/codebug/internal/trace"
)

// TestHandlerInjectsTraceAndRequestID 是这套日志最核心的断言：
// 业务代码只写 slog.InfoContext，标识由 handler 从 context 补上。
func TestHandlerInjectsTraceAndRequestID(t *testing.T) {
	var buf bytes.Buffer
	h := ctxHandler{Handler: slog.NewJSONHandler(&buf, nil)}
	logger := slog.New(h)

	ctx, _ := trace.Continue(context.Background(), "")
	ctx = WithRequestID(ctx, "req-123")

	logger.InfoContext(ctx, "任务开始", "task", "t1")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("日志不是合法 JSON: %v\n%s", err, buf.String())
	}
	for _, k := range []string{"trace_id", "span_id", "request_id"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("缺少字段 %s: %v", k, rec)
		}
	}
	if rec["request_id"] != "req-123" {
		t.Fatalf("request_id 不对: %v", rec["request_id"])
	}
	if rec["task"] != "t1" {
		t.Fatalf("业务字段丢了: %v", rec)
	}
}

// TestHandlerWithoutContext 确认没有追踪上下文时不会塞空字段。
// 塞空 trace_id 会让「按 trace_id 过滤」查出所有无链路的日志。
func TestHandlerWithoutContext(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(ctxHandler{Handler: slog.NewJSONHandler(&buf, nil)})

	logger.Info("启动完成")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("日志不是合法 JSON: %v", err)
	}
	if _, ok := rec["trace_id"]; ok {
		t.Fatalf("没有链路时不该出现 trace_id: %v", rec)
	}
}

// TestWithAttrsKeepsInjection 确认带子 logger 时仍然注入。
// WithAttrs 返回的是新 handler，包装丢了就等于所有带字段的日志都失去链路。
func TestWithAttrsKeepsInjection(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(ctxHandler{Handler: slog.NewJSONHandler(&buf, nil)}).With("instance", "a1")

	ctx, _ := trace.Continue(context.Background(), "")
	logger.InfoContext(ctx, "带字段的日志")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("日志不是合法 JSON: %v", err)
	}
	if _, ok := rec["trace_id"]; !ok {
		t.Fatalf("With 之后丢了 trace_id: %v", rec)
	}
	if rec["instance"] != "a1" {
		t.Fatalf("With 的字段丢了: %v", rec)
	}
}

// TestBridgeConvertsStdlibLog 确认存量的 log.Printf 也输出成 JSON。
// 桥接不做的话，一个进程里会同时有两种格式，采集端要写两套解析。
func TestBridgeConvertsStdlibLog(t *testing.T) {
	var buf bytes.Buffer
	b := &bridge{logger: slog.New(slog.NewJSONHandler(&buf, nil))}

	if _, err := b.Write([]byte("[codebug] 任务 t1 完成\n")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("桥接后不是合法 JSON: %v\n%s", err, buf.String())
	}
	if rec["msg"] != "[codebug] 任务 t1 完成" {
		t.Fatalf("消息内容不对: %v", rec["msg"])
	}
	if rec["level"] != "INFO" {
		t.Fatalf("级别不对: %v", rec["level"])
	}
}

// TestBridgeSkipsEmptyLine 确认空行不会产出空日志。
func TestBridgeSkipsEmptyLine(t *testing.T) {
	var buf bytes.Buffer
	b := &bridge{logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	_, _ = b.Write([]byte("\n"))
	if buf.Len() != 0 {
		t.Fatalf("空行不该产生日志，实际: %s", buf.String())
	}
}

// TestParseLevel 覆盖级别解析，非法值回落 info。
func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"":        slog.LevelInfo,
		"乱写":      slog.LevelInfo,
	}
	for raw, want := range cases {
		if got := parseLevel(raw); got != want {
			t.Errorf("parseLevel(%q) = %v，期望 %v", raw, got, want)
		}
	}
}

// TestSetupDoesNotPanic 确认装配本身可用，并把全局 logger 换掉。
func TestSetupDoesNotPanic(t *testing.T) {
	old := slog.Default()
	oldWriter := log.Writer()
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(oldWriter)
	})

	Setup("warn", "json")
	if slog.Default() == old {
		t.Fatal("Setup 应该替换全局 logger")
	}
}
