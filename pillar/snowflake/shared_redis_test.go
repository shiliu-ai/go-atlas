package snowflake

import (
	"context"
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"

	"github.com/shiliu-ai/go-atlas/atlas"
)

type stubAllocator struct {
	id int64
}

func (s *stubAllocator) Acquire(_ context.Context) (int64, error) { return s.id, nil }
func (s *stubAllocator) Renew(_ context.Context) (bool, error)    { return true, nil }
func (s *stubAllocator) Release(_ context.Context) error          { return nil }
func (s *stubAllocator) Close() error                             { return nil }

func TestWithSharedRedis_FailsWithoutPriorRedisPillar(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic when snowflake.WithSharedRedis is used without a prior Redis pillar")
		}
	}()
	_ = atlas.New("snowflake-missing-redis",
		atlas.WithConfigPaths(t.TempDir()),
		Pillar(WithSharedRedis()),
	)
}

func TestInit_BadConfigFailsEvenWithInjectedAllocator(t *testing.T) {
	dir := t.TempDir()
	content := "snowflake:\n  ttl: \"not-a-duration\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on malformed snowflake.ttl even when allocator is injected")
		}
	}()
	_ = atlas.New("snowflake-bad-cfg",
		atlas.WithConfigPaths(dir),
		Pillar(WithAllocator(&stubAllocator{id: 1})),
	)
}

func TestConfigValidate_AllowsInjectedClientWithoutRedisAddr(t *testing.T) {
	cfg := Config{}.withDefaults()
	if err := cfg.validate(true); err != nil {
		t.Fatalf("validate(true) rejected config without redis.addr: %v", err)
	}
	if err := cfg.validate(false); err == nil {
		t.Fatal("validate(false) accepted config without redis.addr or worker_id")
	}
}

func TestBuildRedisOptions_TLSAndACL(t *testing.T) {
	opts := buildRedisOptions(RedisConfig{
		Addr:     "redis.example.com:6380",
		Username: "sf-user",
		Password: "secret",
		DB:       4,
		TLS:      true,
	})
	if opts.Addr != "redis.example.com:6380" || opts.Username != "sf-user" || opts.Password != "secret" || opts.DB != 4 {
		t.Fatalf("unexpected options: %+v", opts)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected TLS 1.2+ config, got %+v", opts.TLSConfig)
	}

	plain := buildRedisOptions(RedisConfig{Addr: "127.0.0.1:6379"})
	if plain.TLSConfig != nil {
		t.Fatal("expected nil TLSConfig when TLS=false")
	}
}
