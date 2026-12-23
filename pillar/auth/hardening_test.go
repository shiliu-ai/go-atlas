package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
)

func newTestJWTForHardening(t *testing.T, cfg Config) *JWT {
	t.Helper()
	j, err := newJWT(cfg)
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	return j
}

func TestParse_WrappedErrorsPreserveErrTokenInvalidSentinel(t *testing.T) {
	j := newTestJWTForHardening(t, Config{
		Secret:        testSecret,
		Issuer:        "issuer-a",
		ValidIssuers:  []string{"issuer-a"},
		AccessExpire:  time.Minute,
		RefreshExpire: time.Hour,
		Leeway:        0,
		SigningMethod: "HS256",
	})

	// 1. Malformed token
	if _, err := j.ParseAccess("not-a-jwt"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("malformed token: errors.Is(err, ErrTokenInvalid) = false, err=%v", err)
	}

	// 2. Wrong signature
	other := newTestJWTForHardening(t, Config{Secret: otherSecret, AccessExpire: time.Minute, RefreshExpire: time.Hour})
	badSig, err := other.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.ParseAccess(badSig); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("bad signature: errors.Is(err, ErrTokenInvalid) = false, err=%v", err)
	}

	// 3. Wrong issuer
	wrongIss := newTestJWTForHardening(t, Config{
		Secret:       testSecret,
		Issuer:       "issuer-b",
		ValidIssuers: []string{"issuer-b"},
		AccessExpire: time.Minute,
	})
	tokWrongIss, err := wrongIss.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.ParseAccess(tokWrongIss); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("wrong issuer: errors.Is(err, ErrTokenInvalid) = false, err=%v", err)
	}
	// Still matches category sentinel ErrUnauthorized too.
	if _, err := j.ParseAccess(tokWrongIss); !errors.Is(err, aerrors.ErrUnauthorized) {
		t.Fatalf("wrong issuer must also match aerrors.ErrUnauthorized, err=%v", err)
	}
}

func TestGenerate_RejectsEmptyUserID(t *testing.T) {
	j := newTestJWTForHardening(t, Config{Secret: testSecret})
	if _, err := j.GeneratePair(context.Background(), "", nil); err == nil {
		t.Fatal("GeneratePair should reject empty userID")
	}
	if _, err := j.GenerateAccess("", nil); err == nil {
		t.Fatal("GenerateAccess should reject empty userID")
	}
}

func TestRevokeFamilyOnReuse_SurvivesCancelledRequestContext(t *testing.T) {
	store := NewMemoryStore()
	j := newTestJWTForHardening(t, Config{Secret: testSecret, RefreshExpire: time.Hour})
	j.store = store

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	j.revokeFamilyOnReuse(cancelledCtx, RefreshRecord{
		JTI:      "jti-1",
		FamilyID: "fam-cancelled",
		UserID:   "u1",
	})

	revoked, err := store.FamilyRevoked(context.Background(), "fam-cancelled")
	if err != nil || !revoked {
		t.Fatalf("expected family revoked even when caller ctx was cancelled, got revoked=%v err=%v", revoked, err)
	}
}
