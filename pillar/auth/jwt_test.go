package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
)

// HS256 secrets must be at least 32 bytes, so the fixtures are too.
const (
	testSecret  = "0123456789abcdef0123456789abcdef"
	otherSecret = "fedcba9876543210fedcba9876543210"
)

func newTestJWT(t *testing.T, mutate ...func(*Config)) *JWT {
	t.Helper()
	cfg := Config{
		Secret: testSecret,
		// Signs and verifies its own tokens, so it both stamps "test" and
		// accepts it. The two are separate fields on purpose — see
		// identity.go — and a service that only verifies would set the
		// second alone.
		Issuer:        "test",
		ValidIssuers:  []string{"test"},
		AccessExpire:  time.Hour,
		RefreshExpire: 24 * time.Hour,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	j, err := newJWT(cfg)
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	return j
}

func signWith(t *testing.T, j *JWT, claims jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(j.keys.active.method, claims)
	s, err := tok.SignedString(j.keys.active.sign)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func assertUnauthorized(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	var ae *aerrors.Error
	if !errors.As(err, &ae) {
		t.Fatalf("error is not *aerrors.Error: %T (%v)", err, err)
	}
	if ae.Code() != aerrors.CodeUnauthorized {
		t.Fatalf("error code = %d, want %d", ae.Code(), aerrors.CodeUnauthorized)
	}
}

// TestParse covers the happy path and every validation failure. All
// failures must surface as *aerrors.Error with CodeUnauthorized so the
// response layer maps them to HTTP 401.
func TestParse(t *testing.T) {
	j := newTestJWT(t)
	other := newTestJWT(t, func(c *Config) { c.Secret = otherSecret })

	cases := []struct {
		name    string
		build   func() string
		wantErr bool
		wantUID string
	}{
		{
			name: "valid token",
			build: func() string {
				tok, err := j.GenerateAccess("u1", map[string]any{"role": "admin"})
				if err != nil {
					t.Fatalf("generate: %v", err)
				}
				return tok
			},
			wantUID: "u1",
		},
		{
			name: "expired token",
			build: func() string {
				past := time.Now().Add(-time.Hour)
				return signWith(t, j, Claims{
					UserID:    "u1",
					TokenType: TokenTypeAccess,
					RegisteredClaims: jwt.RegisteredClaims{
						Issuer:    "test",
						IssuedAt:  jwt.NewNumericDate(past.Add(-time.Hour)),
						ExpiresAt: jwt.NewNumericDate(past),
					},
				})
			},
			wantErr: true,
		},
		{
			name: "bad signature",
			build: func() string {
				return signWith(t, other, Claims{
					UserID:    "u1",
					TokenType: TokenTypeAccess,
					RegisteredClaims: jwt.RegisteredClaims{
						Issuer:    "test",
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
					},
				})
			},
			wantErr: true,
		},
		{
			name:    "malformed",
			build:   func() string { return "not.a.jwt" },
			wantErr: true,
		},
		{
			// Any token shape without a standard "exp" claim must be rejected.
			// This covers legacy {"uid","expire"} tokens that predate the
			// structured Claims format — WithExpirationRequired kicks them
			// out so clients re-authenticate and get a current token.
			name: "no exp claim (legacy / never-expiring)",
			build: func() string {
				return signWith(t, j, jwt.MapClaims{"uid": "u1"})
			},
			wantErr: true,
		},
		{
			// Tokens issued before the typ claim existed cannot be told
			// apart from one another, which is the whole reason typ was
			// added. They are rejected so those clients re-authenticate.
			name: "no typ claim (pre-rotation token)",
			build: func() string {
				return signWith(t, j, Claims{
					UserID: "u1",
					RegisteredClaims: jwt.RegisteredClaims{
						Issuer:    "test",
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
					},
				})
			},
			wantErr: true,
		},
		{
			name: "empty uid",
			build: func() string {
				return signWith(t, j, Claims{
					TokenType: TokenTypeAccess,
					RegisteredClaims: jwt.RegisteredClaims{
						Issuer:    "test",
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
					},
				})
			},
			wantErr: true,
		},
		{
			name: "wrong issuer",
			build: func() string {
				return signWith(t, j, Claims{
					UserID:    "u1",
					TokenType: TokenTypeAccess,
					RegisteredClaims: jwt.RegisteredClaims{
						Issuer:    "some-other-service",
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
					},
				})
			},
			wantErr: true,
		},
		{
			name: "missing issuer",
			build: func() string {
				return signWith(t, j, Claims{
					UserID:    "u1",
					TokenType: TokenTypeAccess,
					RegisteredClaims: jwt.RegisteredClaims{
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
					},
				})
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := j.Parse(tc.build())
			if tc.wantErr {
				assertUnauthorized(t, err)
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if claims.UserID != tc.wantUID {
				t.Fatalf("uid = %q, want %q", claims.UserID, tc.wantUID)
			}
		})
	}
}

// TestParse_PreservesJWTSentinelInChain verifies that the cause chain
// preserves the jwt/v5 sentinels — callers who want to differentiate
// expired vs bad-signature can still do so via errors.Is.
func TestParse_PreservesJWTSentinelInChain(t *testing.T) {
	j := newTestJWT(t)
	other := newTestJWT(t, func(c *Config) { c.Secret = otherSecret })

	expired := signWith(t, j, Claims{
		UserID:    "u1",
		TokenType: TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
		},
	})
	if _, err := j.Parse(expired); !errors.Is(err, jwt.ErrTokenExpired) {
		t.Fatalf("errors.Is(err, jwt.ErrTokenExpired) = false; chain lost: %v", err)
	}

	badSig := signWith(t, other, Claims{
		UserID:    "u1",
		TokenType: TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	if _, err := j.Parse(badSig); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Fatalf("errors.Is(err, jwt.ErrTokenSignatureInvalid) = false; chain lost: %v", err)
	}
}

// TestParse_DoesNotLeakValidationDetail checks that the message handed to
// the client is the generic sentinel, not the parser's internal reason.
func TestParse_DoesNotLeakValidationDetail(t *testing.T) {
	j := newTestJWT(t)
	_, err := j.Parse("not.a.jwt")

	var ae *aerrors.Error
	if !errors.As(err, &ae) {
		t.Fatalf("error is not *aerrors.Error: %T", err)
	}
	if ae.Message() != ErrTokenInvalid.Message() {
		t.Fatalf("message = %q, want the generic %q", ae.Message(), ErrTokenInvalid.Message())
	}
}

// TestTokenTypeSeparation is the regression test for the core issue: an
// access token and a refresh token are structurally identical apart from
// the typ claim, so without it a week-long refresh token would sail
// through the request-authentication path.
func TestTokenTypeSeparation(t *testing.T) {
	j := newTestJWT(t, func(c *Config) { c.RefreshAbsoluteExpire = -1 })

	pair, err := j.GeneratePair(context.Background(), "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	if _, err := j.ParseAccess(pair.RefreshToken); !isSentinel(err, ErrTokenWrongType) {
		t.Fatalf("ParseAccess(refresh token) = %v, want ErrTokenWrongType", err)
	}
	if _, err := j.ParseRefresh(pair.AccessToken); !isSentinel(err, ErrTokenWrongType) {
		t.Fatalf("ParseRefresh(access token) = %v, want ErrTokenWrongType", err)
	}

	access, err := j.ParseAccess(pair.AccessToken)
	if err != nil {
		t.Fatalf("ParseAccess(access token): %v", err)
	}
	refresh, err := j.ParseRefresh(pair.RefreshToken)
	if err != nil {
		t.Fatalf("ParseRefresh(refresh token): %v", err)
	}

	// Both halves belong to the same session so a revoked session can be
	// spotted from an ordinary request, and each carries its own jti.
	if access.SessionID == "" || access.SessionID != refresh.SessionID {
		t.Fatalf("session ids = %q / %q, want equal and non-empty", access.SessionID, refresh.SessionID)
	}
	if access.ID == "" || refresh.ID == "" || access.ID == refresh.ID {
		t.Fatalf("jti = %q / %q, want distinct and non-empty", access.ID, refresh.ID)
	}
}

// TestAudienceIsolation covers services that share signing material: a
// token minted for one audience must not be accepted by the other.
func TestAudienceIsolation(t *testing.T) {
	svcA := newTestJWT(t, func(c *Config) {
		c.Audience = []string{"svc-a"}
		c.ValidAudiences = []string{"svc-a"}
	})
	svcB := newTestJWT(t, func(c *Config) {
		c.Audience = []string{"svc-b"}
		c.ValidAudiences = []string{"svc-b"}
	})

	token, err := svcA.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, err := svcA.ParseAccess(token); err != nil {
		t.Fatalf("issuing service rejected its own token: %v", err)
	}
	if _, err := svcB.ParseAccess(token); err == nil {
		t.Fatal("svc-b accepted a token minted for svc-a")
	}
}

// TestLeewayAbsorbsClockSkew checks that a token which expired a moment
// ago on a slightly fast verifier is still honoured.
func TestLeewayAbsorbsClockSkew(t *testing.T) {
	j := newTestJWT(t, func(c *Config) { c.Leeway = time.Minute })

	token := signWith(t, j, Claims{
		UserID:    "u1",
		TokenType: TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-10 * time.Second)),
		},
	})
	if _, err := j.ParseAccess(token); err != nil {
		t.Fatalf("leeway did not absorb 10s of drift: %v", err)
	}

	strict := newTestJWT(t, func(c *Config) { c.Leeway = time.Nanosecond })
	if _, err := strict.ParseAccess(token); err == nil {
		t.Fatal("token expired 10s ago was accepted with no leeway")
	}
}

// TestIssuedTokensCarryNoNotBefore pins a deliberate omission that is
// easy to "fix" back in: nbf looks like a claim a well-formed token ought
// to have, and adding it costs nothing locally because Leeway hides the
// consequence.
//
// The consequence lands elsewhere. nbf is checked against the verifier's
// clock, and a verifier with no leeway — an older service mid-rollout, or
// another stack — rejects a token issued microseconds ago as "not valid
// yet" the moment its clock trails the issuer's. The failure is
// intermittent and looks like anything but a clock problem. Since a token
// valid from the instant it is minted has nothing to express with nbf
// that iat and exp do not, it is left out.
func TestIssuedTokensCarryNoNotBefore(t *testing.T) {
	j := newTestJWT(t)

	pair, err := j.GeneratePair(context.Background(), "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	access, err := j.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate access: %v", err)
	}

	for name, token := range map[string]string{
		"access":         pair.AccessToken,
		"refresh":        pair.RefreshToken,
		"GenerateAccess": access,
	} {
		t.Run(name, func(t *testing.T) {
			var claims Claims
			if _, _, err := jwt.NewParser().ParseUnverified(token, &claims); err != nil {
				t.Fatalf("parse unverified: %v", err)
			}
			if claims.NotBefore != nil {
				t.Fatalf("token carries nbf=%v; a verifier whose clock trails ours would reject it",
					claims.NotBefore.Time)
			}
			if claims.IssuedAt == nil || claims.ExpiresAt == nil {
				t.Fatal("iat/exp must still be present — they are what bounds the token")
			}
		})
	}

	// A token that does carry nbf is still held to it: this is about what
	// the package mints, not what it accepts.
	future := signWith(t, j, Claims{
		UserID:    "u1",
		TokenType: TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test",
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			NotBefore: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(2 * time.Hour)),
		},
	})
	if _, err := j.ParseAccess(future); err == nil {
		t.Fatal("a token whose nbf is an hour away was accepted")
	}
}

// TestNewJWT_Validation covers the configuration mistakes that must fail
// at startup rather than at the first request.
func TestNewJWT_Validation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"secret too short", Config{Secret: "short"}},
		{"secret missing", Config{}},
		{"unknown method", Config{Secret: testSecret, SigningMethod: "HS999"}},
		{"none algorithm", Config{Secret: testSecret, SigningMethod: "none"}},
		{"access outlives refresh", Config{
			Secret:        testSecret,
			AccessExpire:  48 * time.Hour,
			RefreshExpire: time.Hour,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newJWT(tc.cfg); err == nil {
				t.Fatal("expected newJWT to fail, got nil error")
			}
		})
	}
}

// TestNewJWT_Defaults pins the defaults that matter to security: a short
// access-token window and a capped session lifetime.
func TestNewJWT_Defaults(t *testing.T) {
	j, err := newJWT(Config{Secret: testSecret})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	if j.cfg.AccessExpire != 15*time.Minute {
		t.Fatalf("access_expire default = %s, want 15m", j.cfg.AccessExpire)
	}
	if j.cfg.RefreshExpire != 7*24*time.Hour {
		t.Fatalf("refresh_expire default = %s, want 168h", j.cfg.RefreshExpire)
	}
	if j.cfg.RefreshAbsoluteExpire != 30*24*time.Hour {
		t.Fatalf("refresh_absolute_expire default = %s, want 720h", j.cfg.RefreshAbsoluteExpire)
	}
	if j.cfg.Leeway != 30*time.Second {
		t.Fatalf("leeway default = %s, want 30s", j.cfg.Leeway)
	}

	uncapped, err := newJWT(Config{Secret: testSecret, RefreshAbsoluteExpire: -1})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	if uncapped.cfg.RefreshAbsoluteExpire != 0 {
		t.Fatalf("negative refresh_absolute_expire = %s, want 0 (uncapped)", uncapped.cfg.RefreshAbsoluteExpire)
	}
}
