package log

import (
	"testing"
)

func TestNilContextAndNilGlobalDoNotPanic(t *testing.T) {
	//nolint:staticcheck // intentionally testing nil context safety
	if got := TraceIDFromContext(nil); got != "" {
		t.Fatalf("TraceIDFromContext(nil) = %q", got)
	}
	//nolint:staticcheck
	if got := RequestIDFromContext(nil); got != "" {
		t.Fatalf("RequestIDFromContext(nil) = %q", got)
	}
	//nolint:staticcheck
	if got := ExtractFromContext(nil); len(got) != 0 {
		t.Fatalf("ExtractFromContext(nil) = %v", got)
	}

	prev := Global()
	t.Cleanup(func() { SetGlobal(prev) })

	SetGlobal(nil)
	if Global() == nil {
		t.Fatal("Global() after SetGlobal(nil) must return lazy default logger")
	}
	//nolint:staticcheck
	Info(nil, "nil ctx log must not panic")
}
