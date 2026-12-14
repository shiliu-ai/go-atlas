package atlas

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// TestShutdown_PreShutdownDelay verifies shutdown() waits the configured
// pre_shutdown_delay (after flipping to draining) before returning.
func TestShutdown_PreShutdownDelay(t *testing.T) {
	a := &Atlas{
		srv:      newServer(serverConfig{PreShutdownDelay: 80 * time.Millisecond}),
		registry: newPillarRegistry(),
		logger:   log.NewDefault(log.LevelError),
	}

	start := time.Now()
	if err := a.shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("shutdown returned after %v, want >= 80ms (pre_shutdown_delay)", elapsed)
	}
	if a.readinessValue() != readinessDraining {
		t.Errorf("readiness = %v, want draining", a.readinessValue())
	}
}

// TestShutdown_NoDelayByDefault verifies shutdown() does not wait when
// pre_shutdown_delay is unset (default 0).
func TestShutdown_NoDelayByDefault(t *testing.T) {
	a := &Atlas{
		srv:      newServer(serverConfig{}),
		registry: newPillarRegistry(),
		logger:   log.NewDefault(log.LevelError),
	}

	start := time.Now()
	if err := a.shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("shutdown took %v with no delay configured, want fast", elapsed)
	}
}

func TestShutdown_PreShutdownDelayCancellable(t *testing.T) {
	a := &Atlas{
		srv:      newServer(serverConfig{PreShutdownDelay: 5 * time.Second}),
		registry: newPillarRegistry(),
		logger:   log.NewDefault(log.LevelError),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	if err := a.shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %v; expected ctx cancel to cut drain delay short", elapsed)
	}
}

type summaryStubPillar struct{ name string }

func (p summaryStubPillar) Name() string               { return p.name }
func (p summaryStubPillar) Init(*Core) error           { return nil }
func (p summaryStubPillar) Stop(context.Context) error { return nil }

func TestStartupSummaryFields(t *testing.T) {
	reg := newPillarRegistry()
	reg.Register(summaryStubPillar{name: "redis"})
	reg.Register(summaryStubPillar{name: "databases"})

	a := &Atlas{
		name:     "billing",
		srv:      newServer(serverConfig{Mode: "release", MaxBodyBytes: 10 << 20}),
		coreCfg:  coreConfig{Server: serverConfig{MaxBodyBytes: 10 << 20}, Health: healthConfig{ShowDetails: true}},
		registry: reg,
	}

	fields := a.startupSummaryFields("127.0.0.1:8080")
	got := make(map[string]any, len(fields))
	for _, f := range fields {
		got[f.Key] = f.Value
	}

	if got["name"] != "billing" || got["addr"] != "127.0.0.1:8080" || got["mode"] != "release" {
		t.Fatalf("unexpected core fields: %+v", got)
	}
	pillars, ok := got["pillars"].([]string)
	if !ok || !slices.Equal(pillars, []string{"redis", "databases"}) {
		t.Fatalf("pillars = %#v, want [redis databases]", got["pillars"])
	}
	if got["max_body_bytes"] != int64(10<<20) {
		t.Fatalf("max_body_bytes = %v, want %d", got["max_body_bytes"], int64(10<<20))
	}
	if got["health_details"] != true {
		t.Fatalf("health_details = %v, want true", got["health_details"])
	}
}
