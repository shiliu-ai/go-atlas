package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func FuzzJWTParse(f *testing.F) {
	secret := strings.Repeat("k", 48)
	j, err := newJWT(Config{
		Secret:         secret,
		Issuer:         "fuzz-issuer",
		ValidIssuers:   []string{"fuzz-issuer"},
		Audience:       []string{"fuzz-aud"},
		ValidAudiences: []string{"fuzz-aud"},
		AccessExpire:   15 * time.Minute,
		RefreshExpire:  time.Hour,
	})
	if err != nil {
		f.Fatalf("newJWT: %v", err)
	}

	// Build a deterministic valid access token so coordinator and fuzz worker
	// processes share the exact same byte-for-byte seed token.
	fixedIssuedAt := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	fixedExpiresAt := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	validAccess, err := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		UserID:    "user-42",
		TokenType: TokenTypeAccess,
		Metadata:  map[string]any{"role": "member"},
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "fuzz-issuer",
			Subject:   "user-42",
			Audience:  jwt.ClaimStrings{"fuzz-aud"},
			ExpiresAt: jwt.NewNumericDate(fixedExpiresAt),
			IssuedAt:  jwt.NewNumericDate(fixedIssuedAt),
			ID:        "fuzz-seed-jti",
		},
	}).SignedString([]byte(secret))
	if err != nil {
		f.Fatalf("sign deterministic access token: %v", err)
	}

	seeds := []string{
		"",
		"not-a-jwt",
		"a.b.c",
		"...",
		// alg:none unsigned token attempt
		"eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJ1aWQiOiJhZG1pbiIsInR5cCI6ImFjY2VzcyJ9.",
		validAccess,
		validAccess + "x",
		validAccess[:len(validAccess)/2],
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		claims, err := j.ParseAccess(raw)
		if raw == validAccess {
			if err != nil || claims == nil || claims.UserID != "user-42" {
				t.Fatalf("valid access token rejected: claims=%+v err=%v", claims, err)
			}
			// Access token must never be accepted as a refresh token.
			if _, rErr := j.ParseRefresh(raw); !errors.Is(rErr, ErrTokenWrongType) {
				t.Fatalf("access token parsed as refresh: err=%v, want ErrTokenWrongType", rErr)
			}
			return
		}

		// Arbitrary fuzzed inputs must not forge a valid signature.
		if err == nil {
			t.Fatalf("unexpectedly accepted forged access token %q -> claims=%+v", raw, claims)
		}
		if _, rErr := j.ParseRefresh(raw); rErr == nil {
			t.Fatalf("unexpectedly accepted forged refresh token %q", raw)
		}
	})
}
