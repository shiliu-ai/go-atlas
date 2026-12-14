package cache

import (
	"context"
	"crypto/tls"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestBuildRedisOptions_TLSAndACL(t *testing.T) {
	opts := buildRedisOptions(RedisConfig{
		Addr:         "redis.example.com:6380",
		Username:     "app-user",
		Password:     "secret",
		DB:           2,
		TLS:          true,
		PoolSize:     32,
		MinIdleConns: 4,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})

	if opts.Addr != "redis.example.com:6380" || opts.Username != "app-user" || opts.Password != "secret" || opts.DB != 2 {
		t.Fatalf("unexpected basic options: %+v", opts)
	}
	if opts.PoolSize != 32 || opts.MinIdleConns != 4 {
		t.Fatalf("unexpected pool options: size=%d minIdle=%d", opts.PoolSize, opts.MinIdleConns)
	}
	if opts.DialTimeout != 3*time.Second || opts.ReadTimeout != 2*time.Second || opts.WriteTimeout != 2*time.Second {
		t.Fatalf("unexpected timeouts: dial=%v read=%v write=%v", opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected TLS 1.2+ config when TLS=true, got %+v", opts.TLSConfig)
	}

	plain := buildRedisOptions(RedisConfig{Addr: "127.0.0.1:6379"})
	if plain.TLSConfig != nil {
		t.Fatal("expected nil TLSConfig when TLS=false")
	}
}

func TestNewRedisLock_PrefixAndUniqueOwner(t *testing.T) {
	c := &RedisCache{client: redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})}
	defer func() { _ = c.client.Close() }()

	l1 := c.NewLock("order:123", 10*time.Second)
	l2 := c.NewLock("order:123", 10*time.Second)
	if l1.key != "lock:order:123" {
		t.Fatalf("lock key = %q, want lock:order:123", l1.key)
	}
	if l1.value == "" || l1.value == l2.value {
		t.Fatalf("expected distinct non-empty owner tokens, got %q and %q", l1.value, l2.value)
	}
}

func TestRedisCache_GetFoundAndLockIntegration(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	rc, err := newRedis(RedisConfig{Addr: addr, DialTimeout: 500 * time.Millisecond})
	if err != nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	defer func() { _ = rc.Stop(context.Background()) }()

	ctx := context.Background()
	key := "atlas:test:cache:empty:" + time.Now().Format("150405.000000")
	defer func() { _ = rc.Del(ctx, key) }()

	// Missing key -> ("", false, nil)
	if val, found, err := rc.GetFound(ctx, key); err != nil || found || val != "" {
		t.Fatalf("missing key: got (%q, %v, %v), want (\"\", false, nil)", val, found, err)
	}

	// Empty string cached -> ("", true, nil)
	if err := rc.Set(ctx, key, "", 10*time.Second); err != nil {
		t.Fatalf("Set empty: %v", err)
	}
	if val, found, err := rc.GetFound(ctx, key); err != nil || !found || val != "" {
		t.Fatalf("empty cached key: got (%q, %v, %v), want (\"\", true, nil)", val, found, err)
	}

	// Lock acquire / extend / release
	l := rc.NewLock(key, 5*time.Second)
	ok, err := l.Acquire(ctx)
	if err != nil || !ok {
		t.Fatalf("Acquire = (%v, %v), want (true, nil)", ok, err)
	}
	ext, err := l.Extend(ctx, 10*time.Second)
	if err != nil || !ext {
		t.Fatalf("Extend = (%v, %v), want (true, nil)", ext, err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
