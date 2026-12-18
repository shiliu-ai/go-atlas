package auth

import (
	"context"
	"fmt"
	"sync"
	"time"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
)

// Refresh-flow sentinel errors. All map to HTTP 401 except ErrNoStore,
// which is a configuration mistake rather than a client problem, and
// ErrStoreUnavailable, which is a dependency outage.
var (
	// ErrRefreshUnknown means the token was never issued, has already
	// expired out of the Store, or belongs to a session that was revoked.
	ErrRefreshUnknown = aerrors.New(aerrors.CodeUnauthorized, "refresh token is not recognized").WithReason("REFRESH_UNKNOWN")
	// ErrRefreshReused means a refresh token was presented twice. The
	// first use rotated it away, so a second use is either a stolen token
	// or a client that failed to persist the rotation — both are handled
	// by revoking the whole family.
	ErrRefreshReused = aerrors.New(aerrors.CodeUnauthorized, "refresh token has already been used").WithReason("REFRESH_REUSED")
	// ErrTokenRevoked means the session or the user's tokens were revoked.
	ErrTokenRevoked = aerrors.New(aerrors.CodeUnauthorized, "token has been revoked").WithReason("TOKEN_REVOKED")
	// ErrSessionExpired means the token family reached RefreshAbsoluteExpire.
	ErrSessionExpired = aerrors.New(aerrors.CodeUnauthorized, "session has expired, re-authentication required").WithReason("SESSION_EXPIRED")
	// ErrClientUnregistered means the session was opened under a client
	// that no longer has an entry under auth.clients — it was removed or
	// renamed. The session cannot be rotated on a policy that is gone, and
	// resolving it to the defaults would silently move it onto a window it
	// was configured out of, so the client re-authenticates instead.
	ErrClientUnregistered = aerrors.New(aerrors.CodeUnauthorized, "session client is no longer configured, re-authentication required").WithReason("CLIENT_UNREGISTERED")
	// ErrNoStore means refresh rotation or revocation was attempted
	// without a Store configured on the auth Pillar.
	ErrNoStore = aerrors.New(aerrors.CodeInternal, "auth: no token store configured").WithReason("NO_STORE")
	// ErrStoreUnavailable means the Store could not be reached.
	ErrStoreUnavailable = aerrors.New(aerrors.CodeServiceUnavail, "authentication store unavailable").WithReason("STORE_UNAVAILABLE")
)

// RefreshRecord is the server-side state for one issued refresh token.
//
// Refresh tokens are the long-lived half of the pair, so they are the half
// that gets server-side state: without a record there is no way to rotate
// them, detect replay, or cut a session short before its exp.
type RefreshRecord struct {
	// JTI is the refresh token's "jti" claim — the record's identity.
	JTI string `json:"jti"`
	// FamilyID ties every rotation of one login together. Detecting reuse
	// of any token in the family invalidates all of them.
	FamilyID string `json:"fid"`
	// UserID is the subject the token was issued to.
	UserID string `json:"uid"`
	// ClientID names the session policy this family was issued under, so
	// every rotation reuses the same lifetimes instead of falling back to
	// the defaults. Empty means the default policy. Records written before
	// per-client policies existed decode to empty, which is correct: they
	// were issued under the defaults.
	ClientID string `json:"cid,omitempty"`
	// IssuedAt is when this particular token was minted.
	IssuedAt time.Time `json:"iat"`
	// ExpiresAt is when this particular token stops being valid.
	ExpiresAt time.Time `json:"exp"`
	// FamilyIssuedAt is when the family's first token was minted, used to
	// enforce RefreshAbsoluteExpire across rotations.
	FamilyIssuedAt time.Time `json:"fiat"`
	// UsedAt is when the token was first consumed. Stores fill it only on
	// the record they return alongside ErrRefreshReused; it is what lets
	// Refresh tell a client racing itself (two tabs, a retried request)
	// apart from a replay long after the fact. A store that cannot say
	// leaves it zero, which keeps the strict behaviour: no grace.
	UsedAt time.Time `json:"uat,omitempty"`
}

// Store persists refresh-token state. It is what turns a stateless JWT
// setup into one that can rotate tokens, detect replay, and revoke a
// session or a user before the tokens expire on their own.
//
// Implementations must be safe for concurrent use. ConsumeRefresh in
// particular must be atomic: two simultaneous refreshes of the same token
// must not both succeed, or replay detection is defeated by a race.
type Store interface {
	// SaveRefresh records a newly issued refresh token.
	SaveRefresh(ctx context.Context, rec RefreshRecord) error
	// ConsumeRefresh atomically marks jti as used and returns its record.
	// It returns ErrRefreshUnknown if no live record exists, and
	// ErrRefreshReused — along with the record, so the caller can revoke
	// the family — if the token had already been consumed. On reuse the
	// record should carry UsedAt (the first consume) so RefreshReuseGrace
	// can apply; leaving it zero disables the grace for that store.
	ConsumeRefresh(ctx context.Context, jti string) (RefreshRecord, error)
	// RevokeFamily invalidates every refresh token in a family. ttl is how
	// long the tombstone must outlive the tokens it suppresses, and must be
	// positive — a revocation that quietly expires on arrival would report
	// success while leaving the session alive.
	RevokeFamily(ctx context.Context, familyID string, ttl time.Duration) error
	// FamilyRevoked reports whether a family has been revoked.
	FamilyRevoked(ctx context.Context, familyID string) (bool, error)
	// RevokeUserBefore invalidates every token issued to userID at or
	// before cutoff — the "log out everywhere" / "password changed"
	// switch. ttl is how long the marker must be retained, and must be
	// positive for the same reason as RevokeFamily.
	RevokeUserBefore(ctx context.Context, userID string, cutoff time.Time, ttl time.Duration) error
	// UserRevokedAt returns the cutoff set by RevokeUserBefore, or the
	// zero time if the user has none.
	UserRevokedAt(ctx context.Context, userID string) (time.Time, error)
}

// memSweepInterval bounds how often MemoryStore walks its maps to drop
// expired entries, so a busy process does not pay O(n) on every write.
const memSweepInterval = time.Minute

type memRefresh struct {
	rec    RefreshRecord
	used   bool
	usedAt time.Time
}

type memRevocation struct {
	cutoff    time.Time
	expiresAt time.Time
}

// MemoryStore is an in-process Store. It is the right choice for tests and
// for a single-instance deployment, and the wrong one for anything
// replicated: each instance keeps its own state, so a token rotated on one
// instance still looks live on the others and revocation only reaches
// whichever instance handled the call. Use RedisStore behind a load
// balancer.
type MemoryStore struct {
	mu        sync.Mutex
	refresh   map[string]memRefresh
	families  map[string]time.Time
	users     map[string]memRevocation
	lastSweep time.Time
}

// NewMemoryStore creates an in-process Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		refresh:  make(map[string]memRefresh),
		families: make(map[string]time.Time),
		users:    make(map[string]memRevocation),
	}
}

var _ Store = (*MemoryStore)(nil)

func (m *MemoryStore) SaveRefresh(_ context.Context, rec RefreshRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(time.Now())
	m.refresh[rec.JTI] = memRefresh{rec: rec}
	return nil
}

func (m *MemoryStore) ConsumeRefresh(_ context.Context, jti string) (RefreshRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.refresh[jti]
	if !ok {
		return RefreshRecord{}, ErrRefreshUnknown
	}
	if !time.Now().Before(entry.rec.ExpiresAt) {
		delete(m.refresh, jti)
		return RefreshRecord{}, ErrRefreshUnknown
	}
	if entry.used {
		// Keep the record: the caller needs FamilyID to revoke the family,
		// and a third replay must still report reuse.
		rec := entry.rec
		rec.UsedAt = entry.usedAt
		return rec, ErrRefreshReused
	}
	entry.used = true
	entry.usedAt = time.Now()
	m.refresh[jti] = entry
	return entry.rec, nil
}

func (m *MemoryStore) RevokeFamily(_ context.Context, familyID string, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("auth: revoke family: ttl must be positive, got %s", ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.sweepLocked(now)
	m.families[familyID] = now.Add(ttl)
	return nil
}

func (m *MemoryStore) FamilyRevoked(_ context.Context, familyID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.families[familyID]
	if !ok {
		return false, nil
	}
	if !time.Now().Before(until) {
		delete(m.families, familyID)
		return false, nil
	}
	return true, nil
}

func (m *MemoryStore) RevokeUserBefore(_ context.Context, userID string, cutoff time.Time, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("auth: revoke user tokens: ttl must be positive, got %s", ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.sweepLocked(now)
	// Never move the cutoff backwards; a later revocation always wins.
	if prev, ok := m.users[userID]; ok && prev.cutoff.After(cutoff) {
		cutoff = prev.cutoff
	}
	m.users[userID] = memRevocation{cutoff: cutoff, expiresAt: now.Add(ttl)}
	return nil
}

func (m *MemoryStore) UserRevokedAt(_ context.Context, userID string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rev, ok := m.users[userID]
	if !ok {
		return time.Time{}, nil
	}
	if !time.Now().Before(rev.expiresAt) {
		delete(m.users, userID)
		return time.Time{}, nil
	}
	return rev.cutoff, nil
}

// sweepLocked drops expired entries. The caller must hold m.mu.
func (m *MemoryStore) sweepLocked(now time.Time) {
	if now.Sub(m.lastSweep) < memSweepInterval {
		return
	}
	m.lastSweep = now
	for jti, entry := range m.refresh {
		if !now.Before(entry.rec.ExpiresAt) {
			delete(m.refresh, jti)
		}
	}
	for id, until := range m.families {
		if !now.Before(until) {
			delete(m.families, id)
		}
	}
	for id, rev := range m.users {
		if !now.Before(rev.expiresAt) {
			delete(m.users, id)
		}
	}
}
