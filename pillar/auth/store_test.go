package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"testing"
	"time"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
)

// TestMemoryStore_ConsumeRefresh covers the three verdicts the refresh
// flow branches on. Telling them apart is what decides whether a session
// gets torn down: a spent token means someone is replaying a live
// session, an unknown one is just stale or forged.
func TestMemoryStore_ConsumeRefresh(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	rec := RefreshRecord{
		JTI:            "jti-1",
		FamilyID:       "fam-1",
		UserID:         "u1",
		IssuedAt:       time.Now(),
		ExpiresAt:      time.Now().Add(time.Hour),
		FamilyIssuedAt: time.Now(),
	}
	if err := store.SaveRefresh(ctx, rec); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := store.ConsumeRefresh(ctx, "jti-1")
	if err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if got.FamilyID != "fam-1" || got.UserID != "u1" {
		t.Fatalf("record = %+v, want fam-1/u1", got)
	}

	// The record survives consumption, flagged, because the family id is
	// exactly what the caller needs to revoke the session.
	replayed, err := store.ConsumeRefresh(ctx, "jti-1")
	if !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("second consume = %v, want ErrRefreshReused", err)
	}
	if replayed.FamilyID != "fam-1" {
		t.Fatalf("replayed record lost its family id: %+v", replayed)
	}
	if _, err := store.ConsumeRefresh(ctx, "jti-1"); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("third consume = %v, want ErrRefreshReused", err)
	}

	if _, err := store.ConsumeRefresh(ctx, "never-issued"); !errors.Is(err, ErrRefreshUnknown) {
		t.Fatalf("consume of an unissued jti = %v, want ErrRefreshUnknown", err)
	}
}

func TestMemoryStore_ExpiredRecordIsUnknown(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	if err := store.SaveRefresh(ctx, RefreshRecord{
		JTI:       "jti-old",
		FamilyID:  "fam-1",
		UserID:    "u1",
		IssuedAt:  time.Now().Add(-2 * time.Hour),
		ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	if _, err := store.ConsumeRefresh(ctx, "jti-old"); !errors.Is(err, ErrRefreshUnknown) {
		t.Fatalf("consume of an expired record = %v, want ErrRefreshUnknown", err)
	}
}

func TestMemoryStore_FamilyRevocation(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	revoked, err := store.FamilyRevoked(ctx, "fam-1")
	if err != nil || revoked {
		t.Fatalf("FamilyRevoked before any revocation = %v, %v; want false, nil", revoked, err)
	}

	if err := store.RevokeFamily(ctx, "fam-1", time.Hour); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked, err = store.FamilyRevoked(ctx, "fam-1"); err != nil || !revoked {
		t.Fatalf("FamilyRevoked after revocation = %v, %v; want true, nil", revoked, err)
	}

	// The tombstone expires with the tokens it suppresses.
	if err := store.RevokeFamily(ctx, "fam-2", time.Millisecond); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if revoked, err = store.FamilyRevoked(ctx, "fam-2"); err != nil || revoked {
		t.Fatalf("expired tombstone reported as revoked: %v, %v", revoked, err)
	}

	// A non-positive ttl is a caller bug, not a no-op: reporting success
	// while leaving the session alive is the one outcome a revocation call
	// must never have.
	if err := store.RevokeFamily(ctx, "fam-3", 0); err == nil {
		t.Fatal("RevokeFamily accepted a zero ttl")
	}
	if err := store.RevokeUserBefore(ctx, "u1", time.Now(), 0); err == nil {
		t.Fatal("RevokeUserBefore accepted a zero ttl")
	}
}

// TestMemoryStore_UserRevocationIsMonotonic guards the ordering rule: a
// stale call must never walk an existing cutoff backwards, or a racing
// request could resurrect sessions an operator has just killed.
func TestMemoryStore_UserRevocationIsMonotonic(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	when, err := store.UserRevokedAt(ctx, "u1")
	if err != nil || !when.IsZero() {
		t.Fatalf("UserRevokedAt with no revocation = %v, %v; want zero, nil", when, err)
	}

	now := time.Now()
	if err := store.RevokeUserBefore(ctx, "u1", now, time.Hour); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := store.RevokeUserBefore(ctx, "u1", now.Add(-time.Hour), time.Hour); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	when, err = store.UserRevokedAt(ctx, "u1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if when.Before(now) {
		t.Fatalf("cutoff moved backwards: %v, want no earlier than %v", when, now)
	}
}

// TestMemoryStore_ConcurrentConsume is the property the whole replay
// defence rests on: exactly one caller may spend a given token.
func TestMemoryStore_ConcurrentConsume(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	if err := store.SaveRefresh(ctx, RefreshRecord{
		JTI:       "jti-1",
		FamilyID:  "fam-1",
		UserID:    "u1",
		IssuedAt:  time.Now(),
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	const racers = 32
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		success int
	)
	wg.Add(racers)
	for range racers {
		go func() {
			defer wg.Done()
			if _, err := store.ConsumeRefresh(ctx, "jti-1"); err == nil {
				mu.Lock()
				success++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if success != 1 {
		t.Fatalf("%d concurrent consumes succeeded, want exactly 1", success)
	}
}

// TestRevokedByCutoff pins the deliberate bias in the comparison: the iat
// claim only has second resolution, so a token minted in the same second
// as the cutoff is treated as revoked rather than allowed.
func TestRevokedByCutoff(t *testing.T) {
	base := time.Now().Truncate(time.Second)

	cases := []struct {
		name     string
		issuedAt time.Time
		cutoff   time.Time
		want     bool
	}{
		{"no cutoff", base, time.Time{}, false},
		{"issued before the cutoff", base.Add(-time.Minute), base, true},
		{"issued in the same second", base, base.Add(500 * time.Millisecond), true},
		{"issued after the cutoff", base.Add(time.Second), base, false},
		{"no iat with a cutoff set", time.Time{}, base, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := revokedByCutoff(tc.issuedAt, tc.cutoff); got != tc.want {
				t.Fatalf("revokedByCutoff = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSentinelErrors_DistinctWithErrorsIs verifies that auth sentinel errors
// carry distinct Reason tags so standard errors.Is tells them apart even when
// they share CodeUnauthorized, while still matching aerrors.ErrUnauthorized.
func TestSentinelErrors_DistinctWithErrorsIs(t *testing.T) {
	if !errors.Is(ErrRefreshReused, ErrRefreshReused) {
		t.Fatal("a sentinel did not match itself")
	}
	if errors.Is(ErrRefreshUnknown, ErrRefreshReused) {
		t.Fatal("two distinct sentinels matched; control flow would misfire")
	}
	if errors.Is(ErrTokenRevoked, ErrSessionExpired) {
		t.Fatal("ErrTokenRevoked matched ErrSessionExpired")
	}
	if !errors.Is(ErrRefreshReused, aerrors.ErrUnauthorized) {
		t.Fatal("reason-scoped auth sentinel must still match aerrors.ErrUnauthorized")
	}
	if !errors.Is(wrapped{ErrRefreshReused}, ErrRefreshReused) {
		t.Fatal("a wrapped sentinel did not match")
	}
	if errors.Is(nil, ErrRefreshReused) {
		t.Fatal("nil matched a sentinel")
	}
}

type wrapped struct{ err error }

func (w wrapped) Error() string { return "wrapped: " + w.err.Error() }
func (w wrapped) Unwrap() error { return w.err }

// TestBuildStore covers the config-driven Store construction, including
// the mistakes that must surface at startup rather than at the first login.
func TestBuildStore(t *testing.T) {
	t.Run("empty config is stateless", func(t *testing.T) {
		store, owned, err := buildStore(StoreConfig{})
		if err != nil || store != nil || owned != nil {
			t.Fatalf("buildStore(zero) = %v, %v, %v; want all nil", store, owned, err)
		}
	})

	t.Run("none driver is stateless", func(t *testing.T) {
		store, _, err := buildStore(StoreConfig{Driver: StoreDriverNone})
		if err != nil || store != nil {
			t.Fatalf("buildStore(none) = %v, %v; want nil, nil", store, err)
		}
	})

	t.Run("memory driver", func(t *testing.T) {
		store, owned, err := buildStore(StoreConfig{Driver: StoreDriverMemory})
		if err != nil {
			t.Fatalf("buildStore(memory): %v", err)
		}
		if _, ok := store.(*MemoryStore); !ok {
			t.Fatalf("store = %T, want *MemoryStore", store)
		}
		// Nothing was dialled, so there is nothing for the Pillar to close.
		if owned != nil {
			t.Fatal("memory driver reported an owned client")
		}
	})

	t.Run("redis driver without an address", func(t *testing.T) {
		if _, _, err := buildStore(StoreConfig{Driver: StoreDriverRedis}); err == nil {
			t.Fatal("expected an error for a missing store.addr")
		}
	})

	t.Run("unreachable redis fails at startup", func(t *testing.T) {
		// Port 1 is reserved and never listening.
		if _, _, err := buildStore(StoreConfig{Driver: StoreDriverRedis, Addr: "127.0.0.1:1"}); err == nil {
			t.Fatal("expected a dial error, got nil")
		}
	})

	t.Run("unknown driver", func(t *testing.T) {
		if _, _, err := buildStore(StoreConfig{Driver: "postgres"}); err == nil {
			t.Fatal("expected an error for an unknown driver")
		}
	})

	t.Run("redis driver", func(t *testing.T) {
		store, owned, err := buildStore(StoreConfig{
			Driver:    StoreDriverRedis,
			Addr:      testRedisAddr(),
			KeyPrefix: "atlas:authtest:buildstore:",
		})
		if err != nil {
			t.Skipf("redis not reachable at %s: %v", testRedisAddr(), err)
		}
		defer func() { _ = owned.Close() }()

		if owned == nil {
			t.Fatal("redis driver did not report the client it dialled; it would leak on Stop")
		}
		rs, ok := store.(*RedisStore)
		if !ok {
			t.Fatalf("store = %T, want *RedisStore", store)
		}
		if rs.prefix != "atlas:authtest:buildstore:" {
			t.Fatalf("key prefix = %q, want the configured one", rs.prefix)
		}
	})
}

func TestBuildStoreRedisOptions_TLSAndACL(t *testing.T) {
	opts := buildStoreRedisOptions(StoreConfig{
		Addr:     "redis.example.com:6380",
		Username: "auth-user",
		Password: "secret",
		DB:       1,
		TLS:      true,
	})
	if opts.Addr != "redis.example.com:6380" || opts.Username != "auth-user" || opts.Password != "secret" || opts.DB != 1 {
		t.Fatalf("unexpected options: %+v", opts)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected TLS 1.2+ config, got %+v", opts.TLSConfig)
	}

	plain := buildStoreRedisOptions(StoreConfig{Addr: "127.0.0.1:6379"})
	if plain.TLSConfig != nil {
		t.Fatal("expected nil TLSConfig when TLS=false")
	}
}
