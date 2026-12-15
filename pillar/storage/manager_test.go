package storage

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/shiliu-ai/go-atlas/atlas"
)

func TestNewStorage_UnsupportedDriver(t *testing.T) {
	if _, err := newStorage(context.Background(), Config{Driver: "unknown"}); err == nil {
		t.Fatal("expected error for unsupported storage driver")
	}
}

func TestPillar_LazyLifecycleAndConfigLookup(t *testing.T) {
	dir := t.TempDir()
	cfg := `
server:
  mode: test
storages:
  default:
    driver: cos
    cos:
      bucket_url: "https://example-1250000000.cos.ap-guangzhou.myqcloud.com"
      secret_id: "test-id"
      secret_key: "test-key"
      timeout: 15s
  broken:
    driver: unsupported
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	a, err := atlas.NewE("test-storage",
		atlas.WithConfigPaths(dir),
		Pillar(),
	)
	if err != nil {
		t.Fatalf("atlas.NewE: %v", err)
	}

	mgr := Of(a)
	if mgr.Name() != "storages" {
		t.Fatalf("Name = %q, want storages", mgr.Name())
	}

	names := mgr.Names()
	slices.Sort(names)
	if !slices.Equal(names, []string{"broken", "default"}) {
		t.Fatalf("Names = %v, want [broken default]", names)
	}

	rawCfg, ok := mgr.Config("default")
	if !ok || rawCfg.Driver != "cos" {
		t.Fatalf("Config(default) = (%+v, %v), want driver=cos", rawCfg, ok)
	}
	if _, ok := mgr.Config("missing"); ok {
		t.Fatal("expected Config(missing) to return false")
	}

	// Default initializes lazily and caches the same instance on repeat calls.
	s1, err := mgr.Default()
	if err != nil || s1 == nil {
		t.Fatalf("Default() = (%v, %v), want non-nil Storage", s1, err)
	}
	s2 := mgr.MustGet("default")
	if s1 != s2 {
		t.Fatal("expected lazy registry to return cached instance")
	}

	// Unsupported driver fails lazily on Get, not during Pillar.Init.
	if _, err := mgr.Get("broken"); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
	if _, err := mgr.Get("missing"); err == nil {
		t.Fatal("expected error for unconfigured storage name")
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected MustGet(missing) to panic")
			}
		}()
		_ = mgr.MustGet("missing")
	}()

	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
