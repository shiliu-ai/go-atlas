package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func newStoredJWT(t *testing.T, mutate ...func(*Config)) (*JWT, *MemoryStore) {
	t.Helper()
	j := newTestJWT(t, mutate...)
	store := NewMemoryStore()
	j.store = store
	return j, store
}

// TestRefreshRotation covers the flow RFC 9700 asks for: each refresh
// spends the presented token and issues a new one, and replaying a spent
// token is treated as a compromise rather than a retry — the whole family
// goes, including the copy the honest client is holding.
func TestRefreshRotation(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	first, err := j.GeneratePair(ctx, "u1", map[string]any{"role": "admin"})
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	second, err := j.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh returned the same refresh token; it must rotate")
	}

	// The rotated-away token is spent. Presenting it again is the replay
	// signal.
	if _, err := j.Refresh(ctx, first.RefreshToken); !isSentinel(err, ErrRefreshReused) {
		t.Fatalf("replay of a spent token = %v, want ErrRefreshReused", err)
	}

	// Reuse detection takes the session down, so the token the legitimate
	// client holds stops working too — that is the intended blast radius:
	// nobody keeps the session, everybody re-authenticates.
	if _, err := j.Refresh(ctx, second.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("refresh after reuse detection = %v, want ErrTokenRevoked", err)
	}
	if err := j.checkRevocation(ctx, mustParseAccess(t, j, second.AccessToken)); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("access token of a revoked session = %v, want ErrTokenRevoked", err)
	}
}

// TestRefresh_SameSessionAcrossRotations checks that rotation keeps the
// session identity stable, which is what lets a "sign out this device"
// list address one login rather than one token.
func TestRefresh_SameSessionAcrossRotations(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	first, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	second, err := j.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	before := mustParseRefresh(t, j, first.RefreshToken)
	after := mustParseRefresh(t, j, second.RefreshToken)
	if before.SessionID != after.SessionID {
		t.Fatalf("session id changed across rotation: %q -> %q", before.SessionID, after.SessionID)
	}
	if before.ID == after.ID {
		t.Fatal("jti did not change across rotation")
	}
}

// TestRefresh_Rejections covers the inputs that must not yield a new pair.
func TestRefresh_Rejections(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	t.Run("access token", func(t *testing.T) {
		if _, err := j.Refresh(ctx, pair.AccessToken); !isSentinel(err, ErrTokenWrongType) {
			t.Fatalf("Refresh(access token) = %v, want ErrTokenWrongType", err)
		}
	})

	t.Run("token this store never issued", func(t *testing.T) {
		// Correctly signed, but no record backs it — a token from a
		// wiped store, or one an attacker minted with a leaked key.
		stateless := newTestJWT(t)
		orphan, err := stateless.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		if _, err := j.Refresh(ctx, orphan.RefreshToken); !isSentinel(err, ErrRefreshUnknown) {
			t.Fatalf("Refresh(unknown token) = %v, want ErrRefreshUnknown", err)
		}
	})

	t.Run("no store configured", func(t *testing.T) {
		stateless := newTestJWT(t)
		if _, err := stateless.Refresh(ctx, pair.RefreshToken); !isSentinel(err, ErrNoStore) {
			t.Fatalf("Refresh without a store = %v, want ErrNoStore", err)
		}
	})
}

// TestLogout ends one session without touching the user's other logins.
func TestLogout(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	phone, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	laptop, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	if err := j.Logout(ctx, phone.RefreshToken); err != nil {
		t.Fatalf("logout: %v", err)
	}

	if _, err := j.Refresh(ctx, phone.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("refresh after logout = %v, want ErrTokenRevoked", err)
	}
	// Logout must reach the access token too, or "sign out" leaves a
	// working credential behind for the rest of its lifetime.
	if err := j.checkRevocation(ctx, mustParseAccess(t, j, phone.AccessToken)); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("access token after logout = %v, want ErrTokenRevoked", err)
	}

	if _, err := j.Refresh(ctx, laptop.RefreshToken); err != nil {
		t.Fatalf("logging out one session broke another: %v", err)
	}
}

// TestRevokeAll is the password-change switch: every session the user has
// goes at once.
func TestRevokeAll(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	phone, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	laptop, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	other, err := j.GeneratePair(ctx, "u2", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	if err := j.RevokeAll(ctx, "u1"); err != nil {
		t.Fatalf("revoke all: %v", err)
	}

	for name, pair := range map[string]*TokenPair{"phone": phone, "laptop": laptop} {
		if _, err := j.Refresh(ctx, pair.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
			t.Fatalf("%s refresh after revoke-all = %v, want ErrTokenRevoked", name, err)
		}
		if err := j.checkRevocation(ctx, mustParseAccess(t, j, pair.AccessToken)); !isSentinel(err, ErrTokenRevoked) {
			t.Fatalf("%s access token after revoke-all = %v, want ErrTokenRevoked", name, err)
		}
	}

	if err := j.checkRevocation(ctx, mustParseAccess(t, j, other.AccessToken)); err != nil {
		t.Fatalf("revoking u1 affected u2: %v", err)
	}
}

// TestRefreshAbsoluteExpire pins the session lifetime cap: rotation slides
// the refresh window forward, but never past the family's hard deadline,
// so a stolen-and-kept-alive session cannot run indefinitely.
func TestRefreshAbsoluteExpire(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t, func(c *Config) {
		c.RefreshExpire = time.Hour
		c.RefreshAbsoluteExpire = 5 * time.Second
	})

	first, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second).Unix()
	if first.RefreshExpiresAt > deadline {
		t.Fatalf("refresh expiry %d exceeds the absolute cap %d", first.RefreshExpiresAt, deadline)
	}

	second, err := j.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if second.RefreshExpiresAt > first.RefreshExpiresAt {
		t.Fatalf("rotation pushed the expiry past the cap: %d -> %d",
			first.RefreshExpiresAt, second.RefreshExpiresAt)
	}

	// Once the family is past its deadline no further pair can be minted.
	stale := time.Now().Add(-time.Hour)
	if _, err := j.issuePair(ctx, "u1", nil, j.policies.def, "fam", stale, time.Now()); !isSentinel(err, ErrSessionExpired) {
		t.Fatalf("issuePair for an expired family = %v, want ErrSessionExpired", err)
	}

	// An uncapped configuration keeps sliding.
	uncapped, _ := newStoredJWT(t, func(c *Config) {
		c.RefreshExpire = time.Hour
		c.RefreshAbsoluteExpire = -1
	})
	pair, err := uncapped.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if got, want := pair.RefreshExpiresAt, time.Now().Add(time.Hour).Unix(); got < want-5 {
		t.Fatalf("uncapped refresh expiry = %d, want about %d", got, want)
	}
}

// TestClaimsLoader covers re-reading user state at refresh time. Without
// it a role granted at login survives every rotation, so a demoted or
// suspended user keeps minting access tokens with their old privileges.
func TestClaimsLoader(t *testing.T) {
	ctx := context.Background()

	t.Run("metadata is reloaded", func(t *testing.T) {
		j, _ := newStoredJWT(t)
		j.loader = func(_ context.Context, userID string) (map[string]any, error) {
			return map[string]any{"role": "viewer"}, nil
		}

		pair, err := j.GeneratePair(ctx, "u1", map[string]any{"role": "admin"})
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		next, err := j.Refresh(ctx, pair.RefreshToken)
		if err != nil {
			t.Fatalf("refresh: %v", err)
		}
		claims := mustParseAccess(t, j, next.AccessToken)
		if claims.Metadata["role"] != "viewer" {
			t.Fatalf("role = %v, want the reloaded \"viewer\"", claims.Metadata["role"])
		}
	})

	t.Run("loader error aborts the refresh", func(t *testing.T) {
		j, _ := newStoredJWT(t)
		disabled := errors.New("account suspended")
		j.loader = func(context.Context, string) (map[string]any, error) { return nil, disabled }

		pair, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		if _, err := j.Refresh(ctx, pair.RefreshToken); !errors.Is(err, disabled) {
			t.Fatalf("refresh for a suspended account = %v, want the loader error", err)
		}
	})

	t.Run("a transient loader failure does not spend the token", func(t *testing.T) {
		// The loader reaches into the application's own storage, so it is
		// the step most likely to fail for a moment. If that burned the
		// token, the client's retry would look like a replay and take the
		// whole session down — a database blip would become a logout storm.
		j, _ := newStoredJWT(t)
		var calls int
		j.loader = func(context.Context, string) (map[string]any, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("dial tcp: i/o timeout")
			}
			return map[string]any{"role": "viewer"}, nil
		}

		pair, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		if _, err := j.Refresh(ctx, pair.RefreshToken); err == nil {
			t.Fatal("expected the first refresh to fail")
		}
		next, err := j.Refresh(ctx, pair.RefreshToken)
		if err != nil {
			t.Fatalf("retry after a transient loader failure: %v", err)
		}
		if got := mustParseAccess(t, j, next.AccessToken).Metadata["role"]; got != "viewer" {
			t.Fatalf("role = %v, want \"viewer\"", got)
		}
	})

	t.Run("without a loader metadata rides along", func(t *testing.T) {
		j, _ := newStoredJWT(t)
		pair, err := j.GeneratePair(ctx, "u1", map[string]any{"role": "admin"})
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		next, err := j.Refresh(ctx, pair.RefreshToken)
		if err != nil {
			t.Fatalf("refresh: %v", err)
		}
		if got := mustParseAccess(t, j, next.AccessToken).Metadata["role"]; got != "admin" {
			t.Fatalf("role = %v, want the carried-over \"admin\"", got)
		}
	})
}

// TestReplayDoesNotAmplifyLoaderCalls pins the bound on the work a stolen
// token can trigger. The loader runs before the token is spent, so that a
// transient failure there does not burn it — but that would let anyone
// holding a spent token drive unbounded queries into the application's
// user store by replaying it. The first replay revokes the family; every
// replay after it must be rejected before reaching the loader.
func TestReplayDoesNotAmplifyLoaderCalls(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	var loaderCalls int
	j.loader = func(context.Context, string) (map[string]any, error) {
		loaderCalls++
		return nil, nil
	}

	first, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if _, err := j.Refresh(ctx, first.RefreshToken); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := j.Refresh(ctx, first.RefreshToken); !isSentinel(err, ErrRefreshReused) {
		t.Fatalf("first replay = %v, want ErrRefreshReused", err)
	}

	before := loaderCalls
	for range 10 {
		if _, err := j.Refresh(ctx, first.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
			t.Fatalf("replay of a revoked session = %v, want ErrTokenRevoked", err)
		}
	}
	if loaderCalls != before {
		t.Fatalf("10 replays of a dead session made %d loader calls, want 0", loaderCalls-before)
	}
}

// TestRefresh_RevokedDuringLoad closes the window the pre-check leaves
// open: a session revoked while the loader is in flight must not still be
// handed a fresh pair.
func TestRefresh_RevokedDuringLoad(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	// Revoke from inside the loader, i.e. after the pre-check has passed.
	j.loader = func(ctx context.Context, userID string) (map[string]any, error) {
		return nil, j.RevokeAll(ctx, userID)
	}
	if _, err := j.Refresh(ctx, pair.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("refresh revoked mid-flight = %v, want ErrTokenRevoked", err)
	}
}

// TestConcurrentRefresh checks that replay detection is not defeated by a
// race: two clients presenting the same token at the same instant must
// produce exactly one new pair.
func TestConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	const racers = 16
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
			_, err := j.Refresh(ctx, pair.RefreshToken)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				success++
			case isSentinel(err, ErrRefreshReused), isSentinel(err, ErrTokenRevoked):
				reused++
			default:
				t.Errorf("unexpected refresh error: %v", err)
			}
		}()
	}
	wg.Wait()

	if success != 1 {
		t.Fatalf("%d concurrent refreshes succeeded, want exactly 1", success)
	}
	if reused != racers-1 {
		t.Fatalf("%d refreshes were rejected, want %d", reused, racers-1)
	}
}

func mustParseAccess(t *testing.T, j *JWT, token string) *Claims {
	t.Helper()
	claims, err := j.ParseAccess(token)
	if err != nil {
		t.Fatalf("parse access token: %v", err)
	}
	return claims
}

func mustParseRefresh(t *testing.T, j *JWT, token string) *Claims {
	t.Helper()
	claims, err := j.ParseRefresh(token)
	if err != nil {
		t.Fatalf("parse refresh token: %v", err)
	}
	return claims
}

// TestRefreshReuseGrace covers the window for clients racing themselves:
// a spent token presented again shortly after its first use gets another
// pair of the same session, while the same reuse past the window — or with
// the grace off — still revokes the family.
func TestRefreshReuseGrace(t *testing.T) {
	ctx := context.Background()

	t.Run("within grace issues a pair and keeps the session", func(t *testing.T) {
		j, _ := newStoredJWT(t, func(c *Config) { c.RefreshReuseGrace = 30 * time.Second })
		first, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		winner, err := j.Refresh(ctx, first.RefreshToken)
		if err != nil {
			t.Fatalf("first refresh: %v", err)
		}
		loser, err := j.Refresh(ctx, first.RefreshToken)
		if err != nil {
			t.Fatalf("reuse within grace = %v, want a new pair", err)
		}
		if mustParseRefresh(t, j, loser.RefreshToken).SessionID != mustParseRefresh(t, j, first.RefreshToken).SessionID {
			t.Fatal("grace pair left the session")
		}
		// Both branches stay usable: neither tab is logged out.
		if _, err := j.Refresh(ctx, winner.RefreshToken); err != nil {
			t.Fatalf("winner's token after grace reuse: %v", err)
		}
		if _, err := j.Refresh(ctx, loser.RefreshToken); err != nil {
			t.Fatalf("loser's token after grace reuse: %v", err)
		}
	})

	t.Run("past grace revokes as before", func(t *testing.T) {
		j, store := newStoredJWT(t, func(c *Config) { c.RefreshReuseGrace = 30 * time.Second })
		first, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		second, err := j.Refresh(ctx, first.RefreshToken)
		if err != nil {
			t.Fatalf("first refresh: %v", err)
		}
		// Age the first spend past the window.
		jti := mustParseRefresh(t, j, first.RefreshToken).ID
		store.mu.Lock()
		e := store.refresh[jti]
		e.usedAt = time.Now().Add(-time.Minute)
		store.refresh[jti] = e
		store.mu.Unlock()

		if _, err := j.Refresh(ctx, first.RefreshToken); !isSentinel(err, ErrRefreshReused) {
			t.Fatalf("reuse past grace = %v, want ErrRefreshReused", err)
		}
		if _, err := j.Refresh(ctx, second.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
			t.Fatalf("refresh after reuse past grace = %v, want ErrTokenRevoked", err)
		}
	})

	t.Run("grace off is strict", func(t *testing.T) {
		j, _ := newStoredJWT(t)
		first, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		if _, err := j.Refresh(ctx, first.RefreshToken); err != nil {
			t.Fatalf("first refresh: %v", err)
		}
		if _, err := j.Refresh(ctx, first.RefreshToken); !isSentinel(err, ErrRefreshReused) {
			t.Fatalf("reuse with grace off = %v, want ErrRefreshReused", err)
		}
	})

	t.Run("revoked session gets no grace", func(t *testing.T) {
		j, _ := newStoredJWT(t, func(c *Config) { c.RefreshReuseGrace = 30 * time.Second })
		first, err := j.GeneratePair(ctx, "u1", nil)
		if err != nil {
			t.Fatalf("generate pair: %v", err)
		}
		second, err := j.Refresh(ctx, first.RefreshToken)
		if err != nil {
			t.Fatalf("first refresh: %v", err)
		}
		if err := j.Logout(ctx, second.RefreshToken); err != nil {
			t.Fatalf("logout: %v", err)
		}
		if _, err := j.Refresh(ctx, first.RefreshToken); err == nil {
			t.Fatal("reuse within grace of a logged-out session succeeded")
		}
	})
}

func TestRefreshReuseGrace_Validation(t *testing.T) {
	for _, d := range []time.Duration{-time.Second, 6 * time.Minute} {
		cfg := Config{
			Secret: testSecret, Issuer: "test", ValidIssuers: []string{"test"},
			AccessExpire: time.Hour, RefreshExpire: 24 * time.Hour,
			RefreshReuseGrace: d,
		}
		if _, err := newJWT(cfg); err == nil {
			t.Errorf("refresh_reuse_grace %s accepted, want an error", d)
		}
	}
}
