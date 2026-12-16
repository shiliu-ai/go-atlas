package ratelimit

import (
	"context"
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/atlas"
)

type fakeRedisPillar struct {
	client *redis.Client
}

func (f *fakeRedisPillar) Name() string                 { return "redis" }
func (f *fakeRedisPillar) Init(_ *atlas.Core) error     { return nil }
func (f *fakeRedisPillar) Stop(_ context.Context) error { return nil }
func (f *fakeRedisPillar) Client() *redis.Client        { return f.client }

func TestPillar_WithSharedRedisAndMiddlewareFallback(t *testing.T) {
	shared := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = shared.Close() }()

	// Configure rate/window only under middleware.rate_limit to confirm fallback works.
	dir := t.TempDir()
	yamlContent := "middleware:\n  rate_limit:\n    rate: 50\n    window: 30s\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := atlas.NewE("rl-shared",
		atlas.WithConfigPaths(dir),
		func(a *atlas.Atlas) { a.Register(&fakeRedisPillar{client: shared}) },
		Pillar(WithSharedRedis()),
	)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}

	rl := Of(a)
	if rl.client != shared {
		t.Fatal("ratelimit Pillar did not bind shared Redis client")
	}
	if rl.ownsClient {
		t.Fatal("shared Redis client must not be owned by ratelimit Pillar")
	}
	if rl.rate != 50 || rl.window != 30*time.Second {
		t.Fatalf("got rate=%d window=%v, want 50 / 30s", rl.rate, rl.window)
	}
	if rl.RateLimiter() != rl {
		t.Fatal("RateLimiter() did not return self")
	}
}

func TestPillar_WithSharedRedisFailsWithoutPriorRedisPillar(t *testing.T) {
	dir := t.TempDir()
	yamlContent := "ratelimit:\n  rate: 10\n  window: 1m\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := atlas.NewE("rl-missing-redis",
		atlas.WithConfigPaths(dir),
		Pillar(WithSharedRedis()),
	)
	if err == nil {
		t.Fatal("expected error when ratelimit.WithSharedRedis has no prior Redis pillar")
	}
}

func TestPillar_MalformedConfigFailsFast(t *testing.T) {
	dir := t.TempDir()
	yamlContent := "ratelimit:\n  window: \"not-a-duration\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	shared := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = shared.Close() }()

	_, err := atlas.NewE("rl-bad-cfg",
		atlas.WithConfigPaths(dir),
		Pillar(WithRedisClient(shared)),
	)
	if err == nil {
		t.Fatal("expected error on malformed ratelimit.window")
	}
}

func TestBuildRedisOptions_TLSAndACL(t *testing.T) {
	opts := buildRedisOptions(Config{
		Addr:     "redis.example.com:6380",
		Username: "rl-user",
		Password: "secret",
		DB:       3,
		TLS:      true,
	})
	if opts.Addr != "redis.example.com:6380" || opts.Username != "rl-user" || opts.Password != "secret" || opts.DB != 3 {
		t.Fatalf("unexpected options: %+v", opts)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected TLS 1.2+ config, got %+v", opts.TLSConfig)
	}

	plain := buildRedisOptions(Config{Addr: "127.0.0.1:6379"})
	if plain.TLSConfig != nil {
		t.Fatal("expected nil TLSConfig when TLS=false")
	}
}
