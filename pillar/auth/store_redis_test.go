package auth

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func testRedisAddr() string {
	if addr := os.Getenv("ATLAS_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

// newTestRedisStore connects to the Redis named by ATLAS_TEST_REDIS_ADDR,
// defaulting to a local server, and skips the test when none is reachable.
// The Store's correctness rests on a Lua script, which only a real server
// can exercise — a fake would be testing the fake.
func newTestRedisStore(t *testing.T) *RedisStore {
	t.Helper()

	addr := testRedisAddr()
	// No retries and a short dial timeout: when there is no server the
	// test should skip immediately rather than spend seconds reconnecting.
	client := redis.NewClient(&redis.Options{
		Addr:        addr,
		MaxRetries:  -1,
		DialTimeout: 500 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// A per-test prefix keeps parallel runs and leftover keys from
	// colliding, and lets the cleanup below be exact.
	prefix := "atlas:authtest:" + t.Name() + ":"
	t.Cleanup(func() {
		ctx := context.Background()
		keys, err := client.Keys(ctx, prefix+"*").Result()
		if err == nil && len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
	})
	return NewRedisStore(client, WithKeyPrefix(prefix))
}

func TestRedisStore_ConsumeRefresh(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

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

	replayed, err := store.ConsumeRefresh(ctx, "jti-1")
	if !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("second consume = %v, want ErrRefreshReused", err)
	}
	if replayed.FamilyID != "fam-1" {
		t.Fatalf("replayed record lost its family id: %+v", replayed)
	}
	if replayed.UsedAt.IsZero() || time.Since(replayed.UsedAt) > time.Minute {
		t.Fatalf("replayed record UsedAt = %v, want the first consume time", replayed.UsedAt)
	}

	if _, err := store.ConsumeRefresh(ctx, "never-issued"); !errors.Is(err, ErrRefreshUnknown) {
		t.Fatalf("consume of an unissued jti = %v, want ErrRefreshUnknown", err)
	}

	// Flagging the record must not drop its expiry, or a used marker would
	// outlive the token it suppresses — or worse, leak forever.
	ttl, err := store.client.PTTL(ctx, store.refreshKey("jti-1")).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}
	if ttl <= 0 || ttl > time.Hour {
		t.Fatalf("ttl after consume = %v, want a positive value under 1h", ttl)
	}
}

func TestRedisStore_SaveRejectsExpiredRecord(t *testing.T) {
	store := newTestRedisStore(t)
	err := store.SaveRefresh(context.Background(), RefreshRecord{
		JTI:       "jti-old",
		ExpiresAt: time.Now().Add(-time.Minute),
	})
	if err == nil {
		t.Fatal("saving an already-expired record succeeded")
	}
}

func TestRedisStore_FamilyRevocation(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	if revoked, err := store.FamilyRevoked(ctx, "fam-1"); err != nil || revoked {
		t.Fatalf("FamilyRevoked before revocation = %v, %v; want false, nil", revoked, err)
	}
	if err := store.RevokeFamily(ctx, "fam-1", time.Minute); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked, err := store.FamilyRevoked(ctx, "fam-1"); err != nil || !revoked {
		t.Fatalf("FamilyRevoked after revocation = %v, %v; want true, nil", revoked, err)
	}
}

func TestRedisStore_UserRevocationIsMonotonic(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	if when, err := store.UserRevokedAt(ctx, "u1"); err != nil || !when.IsZero() {
		t.Fatalf("UserRevokedAt with no revocation = %v, %v; want zero, nil", when, err)
	}

	now := time.Now()
	if err := store.RevokeUserBefore(ctx, "u1", now, time.Minute); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := store.RevokeUserBefore(ctx, "u1", now.Add(-time.Hour), time.Minute); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	when, err := store.UserRevokedAt(ctx, "u1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if when.Before(now.Truncate(time.Millisecond)) {
		t.Fatalf("cutoff moved backwards: %v, want no earlier than %v", when, now)
	}
}

// TestRedisStore_ConcurrentConsume is the reason ConsumeRefresh is a Lua
// script: a read-then-write from Go would let two racing refreshes both
// look like the first use.
func TestRedisStore_ConcurrentConsume(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	if err := store.SaveRefresh(ctx, RefreshRecord{
		JTI:       "jti-race",
		FamilyID:  "fam-1",
		UserID:    "u1",
		IssuedAt:  time.Now(),
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	const racers = 24
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		success int
		reused  int
	)
	wg.Add(racers)
	for range racers {
		go func() {
			defer wg.Done()
			_, err := store.ConsumeRefresh(ctx, "jti-race")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				success++
			case errors.Is(err, ErrRefreshReused):
				reused++
			default:
				t.Errorf("unexpected consume error: %v", err)
			}
		}()
	}
	wg.Wait()

	if success != 1 {
		t.Fatalf("%d concurrent consumes succeeded, want exactly 1", success)
	}
	if reused != racers-1 {
		t.Fatalf("%d consumes reported reuse, want %d", reused, racers-1)
	}
}

// TestRedisStore_EndToEnd drives the full rotation flow through a real
// Redis, which is the configuration production actually runs.
func TestRedisStore_EndToEnd(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	j := newTestJWT(t)
	j.store = store

	first, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	second, err := j.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := j.Refresh(ctx, first.RefreshToken); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("replay = %v, want ErrRefreshReused", err)
	}
	if _, err := j.Refresh(ctx, second.RefreshToken); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("refresh after reuse detection = %v, want ErrTokenRevoked", err)
	}
}

// TestRedisStore_ConcurrentUserRevocation exercises the compare-and-set
// script. A read-then-write from Go could interleave so that an older
// cutoff lands last, quietly restoring sessions an operator just killed.
func TestRedisStore_ConcurrentUserRevocation(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	base := time.Now().Truncate(time.Millisecond)
	const racers = 24

	var wg sync.WaitGroup
	wg.Add(racers)
	for i := range racers {
		go func() {
			defer wg.Done()
			// Interleave newer and older cutoffs; the newest must win
			// regardless of the order the writes actually land in.
			cutoff := base.Add(time.Duration(i) * time.Second)
			if err := store.RevokeUserBefore(ctx, "u1", cutoff, time.Minute); err != nil {
				t.Errorf("revoke: %v", err)
			}
		}()
	}
	wg.Wait()

	got, err := store.UserRevokedAt(ctx, "u1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := base.Add((racers - 1) * time.Second)
	if !got.Equal(want) {
		t.Fatalf("cutoff = %v, want the newest %v", got, want)
	}
}

// TestRedisStore_ConsumeKeepsRecordTTL pins the tombstone lifetime. It has
// to match the token it suppresses: shorter and a later replay comes back
// as an unrecognized token, which does not revoke the family, so a real
// replay would go unpunished; longer and the keys accumulate.
func TestRedisStore_ConsumeKeepsRecordTTL(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	const life = 30 * time.Minute
	if err := store.SaveRefresh(ctx, RefreshRecord{
		JTI:       "jti-ttl",
		FamilyID:  "fam-1",
		UserID:    "u1",
		IssuedAt:  time.Now(),
		ExpiresAt: time.Now().Add(life),
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	before, err := store.client.PTTL(ctx, store.refreshKey("jti-ttl")).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}
	if _, err := store.ConsumeRefresh(ctx, "jti-ttl"); err != nil {
		t.Fatalf("consume: %v", err)
	}
	after, err := store.client.PTTL(ctx, store.refreshKey("jti-ttl")).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}

	if after <= 0 {
		t.Fatalf("ttl after consume = %v; the tombstone lost its expiry", after)
	}
	// Same TTL modulo the round trip, not a substituted constant.
	if drift := before - after; drift < 0 || drift > time.Second {
		t.Fatalf("ttl changed from %v to %v; the tombstone must inherit the record's expiry", before, after)
	}
}

func TestRedisStore_RejectsNonPositiveTTL(t *testing.T) {
	store := newTestRedisStore(t)
	ctx := context.Background()

	if err := store.RevokeFamily(ctx, "fam-1", 0); err == nil {
		t.Fatal("RevokeFamily accepted a zero ttl")
	}
	if err := store.RevokeUserBefore(ctx, "u1", time.Now(), -time.Second); err == nil {
		t.Fatal("RevokeUserBefore accepted a negative ttl")
	}
	// And neither wrote anything.
	if revoked, err := store.FamilyRevoked(ctx, "fam-1"); err != nil || revoked {
		t.Fatalf("FamilyRevoked = %v, %v; want false, nil", revoked, err)
	}
	if when, err := store.UserRevokedAt(ctx, "u1"); err != nil || !when.IsZero() {
		t.Fatalf("UserRevokedAt = %v, %v; want zero, nil", when, err)
	}
}
