package sms

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/shiliu-ai/go-atlas/atlas"
)

func TestNewSMS_UnsupportedDriver(t *testing.T) {
	if _, err := newSMS(Config{Driver: "unknown"}); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
}

func TestTencentSMS_InputValidationAndDefaults(t *testing.T) {
	client, err := NewTencent(TencentConfig{
		SecretID:   "test-id",
		SecretKey:  "test-key",
		AppID:      "1400000000",
		Sign:       "Atlas",
		TemplateID: "100001",
	})
	if err != nil {
		t.Fatalf("NewTencent: %v", err)
	}
	if client.cfg.Region != "ap-guangzhou" {
		t.Fatalf("default Region = %q, want ap-guangzhou", client.cfg.Region)
	}

	if err := client.Send(context.Background(), nil); !errors.Is(err, ErrInvalidPhone) {
		t.Fatalf("Send(nil) = %v, want ErrInvalidPhone", err)
	}
	if err := client.Send(context.Background(), &SendRequest{}); !errors.Is(err, ErrInvalidPhone) {
		t.Fatalf("Send(empty phone) = %v, want ErrInvalidPhone", err)
	}
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestPillar_LazyLifecycleAndHealthWithoutDefault(t *testing.T) {
	dir := t.TempDir()
	cfg := `
server:
  mode: test
sms:
  alerts:
    driver: tencentcloud
    tencent:
      secret_id: id-alerts
      secret_key: key-alerts
      app_id: "1400000001"
      sign: AtlasAlerts
      template_id: "200001"
      region: ap-beijing
  bad:
    driver: unsupported
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	a, err := atlas.NewE("test-sms",
		atlas.WithConfigPaths(dir),
		Pillar(),
	)
	if err != nil {
		t.Fatalf("atlas.NewE: %v", err)
	}

	mgr := Of(a)
	if mgr.Name() != "sms" {
		t.Fatalf("Name = %q, want sms", mgr.Name())
	}

	names := mgr.Names()
	slices.Sort(names)
	if !slices.Equal(names, []string{"alerts", "bad"}) {
		t.Fatalf("Names = %v, want [alerts bad]", names)
	}

	// Health before any instance is initialized must succeed (even with no "default").
	if err := mgr.Health(context.Background()); err != nil {
		t.Fatalf("Health (lazy, uninitialized) = %v, want nil", err)
	}

	// Accessing a valid named instance initializes it and Health remains healthy.
	svc := mgr.MustGet("alerts")
	if svc == nil {
		t.Fatal("MustGet(alerts) returned nil")
	}
	if err := mgr.Health(context.Background()); err != nil {
		t.Fatalf("Health after init = %v, want nil", err)
	}

	// Unsupported driver fails on lazy Get, not during Pillar.Init.
	if _, err := mgr.Get("bad"); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
	if _, err := mgr.Default(); err == nil {
		t.Fatal("expected error for missing default instance")
	}

	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
