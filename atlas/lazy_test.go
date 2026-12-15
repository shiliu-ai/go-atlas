package atlas

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLazyRegistry_SingleInitAndConcurrency(t *testing.T) {
	var initCalls atomic.Int32
	reg := NewLazyRegistry("widget", map[string]string{
		"beta":  "b",
		"alpha": "a",
	}, func(name, cfg string) (string, error) {
		initCalls.Add(1)
		return name + "=" + cfg, nil
	})

	if got := reg.Names(); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("Names = %v, want [alpha beta]", got)
	}

	// Before Get, Snapshot is empty.
	if snap := reg.Snapshot(); len(snap) != 0 {
		t.Fatalf("expected empty snapshot before Get, got %v", snap)
	}

	// Concurrent Gets for the same key initialize only once.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := reg.Get("alpha")
			if err != nil || v != "alpha=a" {
				t.Errorf("Get(alpha) = (%q, %v), want (alpha=a, nil)", v, err)
			}
		}()
	}
	wg.Wait()

	if got := initCalls.Load(); got != 1 {
		t.Fatalf("initFn called %d times, want 1", got)
	}

	snap := reg.Snapshot()
	if len(snap) != 1 || snap["alpha"] != "alpha=a" {
		t.Fatalf("Snapshot = %v, want {alpha:alpha=a}", snap)
	}

	// Reset drains instances.
	prev := reg.Reset()
	if len(prev) != 1 || prev["alpha"] != "alpha=a" {
		t.Fatalf("Reset = %v, want {alpha:alpha=a}", prev)
	}
	if len(reg.Snapshot()) != 0 {
		t.Fatal("expected empty snapshot after Reset")
	}
}

func TestLazyRegistry_ErrorsAndMustGet(t *testing.T) {
	boom := errors.New("dial failed")
	reg := NewLazyRegistry("db", map[string]string{"bad": "x"}, func(_, _ string) (string, error) {
		return "", boom
	})

	if _, err := reg.Get("missing"); err == nil {
		t.Fatal("expected error for unknown instance")
	}
	if _, err := reg.Get("bad"); !errors.Is(err, boom) {
		t.Fatalf("Get(bad) err = %v, want wrapped %v", err, boom)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected MustGet to panic on unknown instance")
		}
	}()
	_ = reg.MustGet("missing")
}

func TestLazyRegistry_DefensivelyCopiesConfigs(t *testing.T) {
	cfgs := map[string]string{"primary": "dsn-1"}
	reg := NewLazyRegistry("db", cfgs, func(_, cfg string) (string, error) {
		return cfg, nil
	})

	// Mutating the caller's map after construction must not affect the registry.
	cfgs["primary"] = "mutated"
	cfgs["injected"] = "evil"

	if got, ok := reg.Config("primary"); !ok || got != "dsn-1" {
		t.Fatalf("Config(primary) = (%q, %v), want (dsn-1, true)", got, ok)
	}
	if _, ok := reg.Config("injected"); ok {
		t.Fatal("caller map mutation leaked into registry")
	}
}
