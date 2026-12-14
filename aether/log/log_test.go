package log

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDefaultLogger_JSONContextFieldsAndLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	l := NewDefault(LevelInfo, WithOutput(&buf), WithJSON()).WithFields(F("service", "billing"))

	ctx := WithRequestID(context.Background(), "req-123")
	ctx = WithTraceID(ctx, "trace-456")
	ctx = WithContextFields(ctx, F("tenant", "t-1"))

	// Debug must be filtered out at LevelInfo.
	l.Debug(ctx, "ignored")
	if buf.Len() != 0 {
		t.Fatalf("debug message was not filtered: %s", buf.String())
	}

	l.Info(ctx, "order created", F("order_id", 42))

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("invalid JSON log output: %v (%s)", err, buf.String())
	}
	for k, want := range map[string]any{
		"msg":        "order created",
		"service":    "billing",
		"request_id": "req-123",
		"trace_id":   "trace-456",
		"tenant":     "t-1",
		"order_id":   float64(42),
	} {
		if got := entry[k]; got != want {
			t.Errorf("field %q = %v (%T), want %v (%T)", k, got, got, want, want)
		}
	}
}

func TestWithContextFields_DoesNotMutateParentSlice(t *testing.T) {
	base := WithContextFields(context.Background(), F("k1", "v1"))
	childA := WithContextFields(base, F("k2", "a"))
	childB := WithContextFields(base, F("k2", "b"))

	aFields := ContextFields(childA)
	bFields := ContextFields(childB)
	if len(aFields) != 2 || aFields[1].Value != "a" {
		t.Fatalf("childA fields corrupted: %+v", aFields)
	}
	if len(bFields) != 2 || bFields[1].Value != "b" {
		t.Fatalf("childB fields corrupted: %+v", bFields)
	}
}

func TestGlobalLogger_SetAndRead(t *testing.T) {
	prev := Global()
	t.Cleanup(func() { SetGlobal(prev) })

	var buf bytes.Buffer
	SetGlobal(NewDefault(LevelWarn, WithOutput(&buf)))
	Warn(context.Background(), "disk almost full", F("pct", 95))
	if !strings.Contains(buf.String(), "disk almost full") {
		t.Fatalf("global Warn output missing message: %q", buf.String())
	}
}
