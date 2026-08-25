package auth

import (
	"context"
	"strings"
	"testing"
	"time"
)

const cliClient = "vibeknow-cli"

// storedJWTWithClients builds an instance with the shipped shape of a
// two-class deployment: a short browser window and a long CLI one.
func storedJWTWithClients(t *testing.T, mutate ...func(*Config)) (*JWT, *MemoryStore) {
	t.Helper()
	return newStoredJWT(t, func(c *Config) {
		c.AccessExpire = time.Minute
		c.RefreshExpire = 7 * 24 * time.Hour
		c.RefreshAbsoluteExpire = 30 * 24 * time.Hour
		c.Clients = []ClientConfig{{
			ID:                    cliClient,
			RefreshExpire:         90 * 24 * time.Hour,
			RefreshAbsoluteExpire: 90 * 24 * time.Hour,
		}}
		for _, m := range mutate {
			m(c)
		}
	})
}

// TestClientPolicy_AppliesAtIssue is the feature itself: two clients, two
// windows, from one instance.
func TestClientPolicy_AppliesAtIssue(t *testing.T) {
	ctx := context.Background()
	j, _ := storedJWTWithClients(t)

	web, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("web pair: %v", err)
	}
	cli, err := j.GeneratePair(ctx, "u1", nil, WithClient(cliClient))
	if err != nil {
		t.Fatalf("cli pair: %v", err)
	}

	assertRefreshWindow(t, "web", web.RefreshExpiresAt, 7*24*time.Hour)
	assertRefreshWindow(t, "cli", cli.RefreshExpiresAt, 90*24*time.Hour)

	// The access token is a request credential either way — its lifetime
	// is not what varies between clients.
	if web.ExpiresAt != cli.ExpiresAt {
		t.Errorf("access expiry differs between clients: %d vs %d", web.ExpiresAt, cli.ExpiresAt)
	}
}

// TestClientPolicy_SurvivesRotation is the reason the client id is stored
// with the record rather than passed per call. Without it the first
// rotation quietly hands a 90-day CLI session the 7-day browser window,
// and nothing anywhere reports a problem — the exact bug the hand-rolled
// signer this replaces had to defend against.
func TestClientPolicy_SurvivesRotation(t *testing.T) {
	ctx := context.Background()
	j, _ := storedJWTWithClients(t)

	pair, err := j.GeneratePair(ctx, "u1", nil, WithClient(cliClient))
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	// Rotate a few times: a demotion could equally show up on the third.
	for i := range 3 {
		pair, err = j.Refresh(ctx, pair.RefreshToken)
		if err != nil {
			t.Fatalf("rotation %d: %v", i+1, err)
		}
		assertRefreshWindow(t, "rotation", pair.RefreshExpiresAt, 90*24*time.Hour)
	}
}

// TestClientPolicy_TombstoneOutlivesLongestClient pins the interaction
// that per-client windows break if nobody looks: a revocation tombstone
// sized for the default window expires while a long-lived client's token
// is still valid, and the revoked session comes back to life.
func TestClientPolicy_TombstoneOutlivesLongestClient(t *testing.T) {
	j, _ := storedJWTWithClients(t)

	if got, want := j.policies.maxRefreshTTL, 90*24*time.Hour; got != want {
		t.Fatalf("tombstone ttl = %s, want %s (the longest client window)", got, want)
	}

	// And it is the longest *refresh* window, not the longest absolute
	// cap: the cap only ever shortens a token's expiry, so no token can
	// outlive its policy's refresh window.
	longCap, _ := newStoredJWT(t, func(c *Config) {
		c.RefreshExpire = time.Hour
		c.RefreshAbsoluteExpire = 1000 * time.Hour
	})
	if got, want := longCap.policies.maxRefreshTTL, time.Hour; got != want {
		t.Fatalf("tombstone ttl = %s, want %s", got, want)
	}
}

// TestClientPolicy_RevokedCLISessionStaysRevoked is the same property
// observed end to end rather than through the field.
func TestClientPolicy_RevokedCLISessionStaysRevoked(t *testing.T) {
	ctx := context.Background()
	j, store := storedJWTWithClients(t)

	pair, err := j.GeneratePair(ctx, "u1", nil, WithClient(cliClient))
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if err := j.Logout(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if _, err := j.Refresh(ctx, pair.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("refresh after logout = %v, want ErrTokenRevoked", err)
	}

	claims, err := j.ParseRefresh(pair.RefreshToken)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	store.mu.Lock()
	until, ok := store.families[claims.SessionID]
	store.mu.Unlock()
	if !ok {
		t.Fatal("no tombstone recorded")
	}
	// The token is good for 90 days; a tombstone that expires first would
	// un-revoke the session.
	tokenExpiry := claims.ExpiresAt.Time
	if until.Before(tokenExpiry) {
		t.Fatalf("tombstone expires %s before the token it suppresses (%s vs %s)",
			tokenExpiry.Sub(until), until, tokenExpiry)
	}
}

// TestClientPolicy_UnknownClientIsRejected: falling back to the defaults
// would hand a client the short window it was configured out of, and a
// typo in a client id would never surface anywhere.
func TestClientPolicy_UnknownClientIsRejected(t *testing.T) {
	ctx := context.Background()
	j, _ := storedJWTWithClients(t)

	_, err := j.GeneratePair(ctx, "u1", nil, WithClient("vibeknow-cl1"))
	if err == nil {
		t.Fatal("an unregistered client id was accepted")
	}
	if !strings.Contains(err.Error(), "vibeknow-cl1") {
		t.Errorf("error does not name the client: %v", err)
	}
}

// TestClientPolicy_Inheritance covers the fields a client leaves unset.
func TestClientPolicy_Inheritance(t *testing.T) {
	j := newTestJWT(t, func(c *Config) {
		c.RefreshExpire = 48 * time.Hour
		c.RefreshAbsoluteExpire = 100 * 24 * time.Hour
		c.Clients = []ClientConfig{
			{ID: "inherits-all"},
			{ID: "own-window", RefreshExpire: 72 * time.Hour},
			{ID: "uncapped", RefreshAbsoluteExpire: -1},
		}
	})

	cases := []struct {
		client   string
		refresh  time.Duration
		absolute time.Duration
	}{
		{"inherits-all", 48 * time.Hour, 100 * 24 * time.Hour},
		{"own-window", 72 * time.Hour, 100 * 24 * time.Hour},
		{"uncapped", 48 * time.Hour, 0},
	}
	for _, tc := range cases {
		t.Run(tc.client, func(t *testing.T) {
			p, err := j.policies.lookup(tc.client)
			if err != nil {
				t.Fatalf("lookup: %v", err)
			}
			if p.refreshExpire != tc.refresh {
				t.Errorf("refresh_expire = %s, want %s", p.refreshExpire, tc.refresh)
			}
			if p.absoluteExpire != tc.absolute {
				t.Errorf("refresh_absolute_expire = %s, want %s", p.absoluteExpire, tc.absolute)
			}
		})
	}
}

// TestClientPolicy_ConfigErrors covers the mistakes that must not start.
func TestClientPolicy_ConfigErrors(t *testing.T) {
	cases := []struct {
		name     string
		clients  []ClientConfig
		contains string
	}{
		{
			// The trap the inheritance check exists for: ask for 90 days,
			// say nothing about the cap, silently get 30.
			name:     "window longer than the inherited cap",
			clients:  []ClientConfig{{ID: "cli", RefreshExpire: 90 * 24 * time.Hour}},
			contains: "silently capped",
		},
		{
			name:     "missing id",
			clients:  []ClientConfig{{RefreshExpire: time.Hour}},
			contains: "id is required",
		},
		{
			name: "duplicate id",
			clients: []ClientConfig{
				{ID: "cli", RefreshAbsoluteExpire: -1},
				{ID: "cli", RefreshAbsoluteExpire: -1},
			},
			contains: "duplicate client id",
		},
		{
			name:     "negative window",
			clients:  []ClientConfig{{ID: "cli", RefreshExpire: -time.Hour}},
			contains: "must be positive",
		},
		{
			name:     "access token outlives the client's refresh window",
			clients:  []ClientConfig{{ID: "cli", RefreshExpire: time.Second}},
			contains: "access_expire",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newJWT(Config{
				Secret:                testSecret,
				AccessExpire:          time.Minute,
				RefreshExpire:         7 * 24 * time.Hour,
				RefreshAbsoluteExpire: 30 * 24 * time.Hour,
				Clients:               tc.clients,
			})
			if err == nil {
				t.Fatal("expected a configuration error, got nil")
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.contains)
			}
		})
	}

	// A cap the client chose for itself is honoured as written, even when
	// it is shorter than the window — that is how "sessions end hard at N"
	// is expressed, and only the *inherited* case is a mistake.
	if _, err := newJWT(Config{
		Secret:                testSecret,
		AccessExpire:          time.Second,
		RefreshExpire:         7 * 24 * time.Hour,
		RefreshAbsoluteExpire: 30 * 24 * time.Hour,
		Clients:               []ClientConfig{{ID: "cli", RefreshExpire: time.Hour, RefreshAbsoluteExpire: time.Minute}},
	}); err != nil {
		t.Fatalf("an explicitly short cap was rejected: %v", err)
	}
}

func assertRefreshWindow(t *testing.T, label string, expiresAt int64, want time.Duration) {
	t.Helper()
	got := time.Until(time.Unix(expiresAt, 0))
	if diff := got - want; diff > 5*time.Second || diff < -5*time.Second {
		t.Errorf("%s refresh window = %s, want about %s", label, got.Round(time.Second), want)
	}
}

// TestClientPolicy_EmptyClientIDIsRejected: WithClient given an empty
// string is almost always an unpopulated variable, and resolving it to the
// defaults would hand the session the short window it was configured out
// of — silently, which is the one outcome this design rules out.
func TestClientPolicy_EmptyClientIDIsRejected(t *testing.T) {
	j, _ := storedJWTWithClients(t)

	if _, err := j.GeneratePair(context.Background(), "u1", nil, WithClient("")); err == nil {
		t.Fatal("WithClient(\"\") was accepted and silently used the default window")
	}
	// Omitting the option entirely is the supported way to ask for the
	// defaults, and must keep working.
	if _, err := j.GeneratePair(context.Background(), "u1", nil); err != nil {
		t.Fatalf("issuing without the option failed: %v", err)
	}
}

// TestClientPolicy_RemovedClientEndsSessionWith401 covers the config
// change nobody thinks of as a deploy risk: retiring a client while its
// sessions are live.
//
// The session genuinely cannot continue — but the status matters as much
// as the failure. lookup's own error is an internal one, correct at issue
// time where it means a programming mistake; returned as-is here it would
// reach the client as a 500, and a CLI reading "500" retries a session
// that can never come back rather than prompting for a fresh login.
func TestClientPolicy_RemovedClientEndsSessionWith401(t *testing.T) {
	ctx := context.Background()
	before, store := storedJWTWithClients(t)

	pair, err := before.GeneratePair(ctx, "u1", nil, WithClient(cliClient))
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	// Same store, same keys, but the client is gone from the config.
	after, _ := newStoredJWT(t, func(c *Config) {
		c.AccessExpire = time.Minute
		c.RefreshExpire = 7 * 24 * time.Hour
		c.RefreshAbsoluteExpire = 30 * 24 * time.Hour
	})
	after.store = store

	_, err = after.Refresh(ctx, pair.RefreshToken)
	if err == nil {
		t.Fatal("a session whose client was retired kept rotating")
	}
	assertUnauthorized(t, err)
	// The cause has to survive: "re-authenticate" is what the client needs,
	// but the operator needs to know which client id went missing.
	if !strings.Contains(err.Error(), cliClient) {
		t.Errorf("error does not name the missing client: %v", err)
	}
}

// TestClientPolicy_HasClient is what a service calls at startup to check
// its own wiring, rather than finding out at the first login of whichever
// class of user it got wrong.
func TestClientPolicy_HasClient(t *testing.T) {
	j, _ := storedJWTWithClients(t)

	if !j.HasClient(cliClient) {
		t.Errorf("HasClient(%q) = false, want true", cliClient)
	}
	if j.HasClient("nope") {
		t.Error("HasClient reported an unregistered client")
	}
	// The default policy is not a client and has no id to look up.
	if j.HasClient("") {
		t.Error("HasClient(\"\") = true; the defaults are not a registered client")
	}
}

// TestClientPolicy_SurvivesRotationOnRedis repeats the rotation property
// against the Store production actually runs on.
//
// MemoryStore keeps the record as a struct, so ClientID survives a
// rotation no matter what its json tag says. RedisStore encodes it, hands
// the bytes to a Lua script that slices a flag byte off the front, and
// decodes what comes back. A field lost anywhere along that path would
// demote every CLI session to the browser window on its first rotation —
// in production only, with the whole memory-backed suite still green.
func TestClientPolicy_SurvivesRotationOnRedis(t *testing.T) {
	ctx := context.Background()
	store := newTestRedisStore(t)
	j := newTestJWT(t, func(c *Config) {
		c.AccessExpire = time.Minute
		c.RefreshExpire = 7 * 24 * time.Hour
		c.RefreshAbsoluteExpire = 30 * 24 * time.Hour
		c.Clients = []ClientConfig{{
			ID:                    cliClient,
			RefreshExpire:         90 * 24 * time.Hour,
			RefreshAbsoluteExpire: 90 * 24 * time.Hour,
		}}
	})
	j.store = store

	pair, err := j.GeneratePair(ctx, "u1", nil, WithClient(cliClient))
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	assertRefreshWindow(t, "redis issue", pair.RefreshExpiresAt, 90*24*time.Hour)

	for i := range 3 {
		pair, err = j.Refresh(ctx, pair.RefreshToken)
		if err != nil {
			t.Fatalf("rotation %d: %v", i+1, err)
		}
		assertRefreshWindow(t, "redis rotation", pair.RefreshExpiresAt, 90*24*time.Hour)
	}

	// And the id really is in the encoded record, not merely implied by a
	// window that happens to match.
	claims, err := j.ParseRefresh(pair.RefreshToken)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	raw, err := store.client.Get(ctx, store.refreshKey(claims.ID)).Result()
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if !strings.Contains(raw, `"cid":"`+cliClient+`"`) {
		t.Fatalf("stored record does not carry the client id: %s", raw)
	}
}

// TestClientPolicy_RecordWithoutClientID covers records written before
// per-client policies existed. They decode to an empty id, which has to
// mean "the defaults" — the window they were actually issued under — and
// not "unknown client", which would log every existing session out on the
// deploy that introduced this feature.
func TestClientPolicy_RecordWithoutClientID(t *testing.T) {
	ctx := context.Background()
	store := newTestRedisStore(t)
	j := newTestJWT(t, func(c *Config) {
		c.AccessExpire = time.Minute
		c.RefreshExpire = 7 * 24 * time.Hour
		c.RefreshAbsoluteExpire = 30 * 24 * time.Hour
		c.Clients = []ClientConfig{{
			ID:                    cliClient,
			RefreshExpire:         90 * 24 * time.Hour,
			RefreshAbsoluteExpire: 90 * 24 * time.Hour,
		}}
	})
	j.store = store

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	claims, err := j.ParseRefresh(pair.RefreshToken)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Rewrite the record in the pre-feature shape: no "cid" key at all.
	key := store.refreshKey(claims.ID)
	raw, err := store.client.Get(ctx, key).Result()
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	legacy := strings.Replace(raw, `"cid":"",`, "", 1)
	if strings.Contains(legacy, `"cid"`) {
		t.Fatalf("omitempty stopped working; the record still carries cid: %s", legacy)
	}
	ttl, err := store.client.PTTL(ctx, key).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}
	if err := store.client.Set(ctx, key, legacy, ttl).Err(); err != nil {
		t.Fatalf("rewrite record: %v", err)
	}

	rotated, err := j.Refresh(ctx, pair.RefreshToken)
	if err != nil {
		t.Fatalf("a record written before this feature existed failed to rotate: %v", err)
	}
	assertRefreshWindow(t, "legacy record", rotated.RefreshExpiresAt, 7*24*time.Hour)
}
