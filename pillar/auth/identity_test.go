package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// mintFor builds a token the way another service would: signed with the
// shared key, carrying whatever iss/aud that service stamps.
func mintFor(t *testing.T, issuer string, audience []string) string {
	t.Helper()
	signer, err := newJWT(Config{
		Secret:       testSecret,
		Issuer:       issuer,
		ValidIssuers: []string{issuer},
		Audience:     audience,
		ValidAudiences: func() []string {
			if len(audience) == 0 {
				return nil
			}
			return audience
		}(),
		AccessExpire: time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT(signer): %v", err)
	}
	token, err := signer.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return token
}

// TestVerifyOnlyServiceAcceptsTheIssuersTokens is the deployment this
// split exists for: one service mints tokens, several others only check
// them. The verifiers name the minter and leave their own issuer empty,
// which is both what they mean and what works.
func TestVerifyOnlyServiceAcceptsTheIssuersTokens(t *testing.T) {
	token := mintFor(t, "auth-service", nil)

	verifier, err := newJWT(Config{
		Secret:       testSecret,
		ValidIssuers: []string{"auth-service"},
		AccessExpire: time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT(verifier): %v", err)
	}
	claims, err := verifier.ParseAccess(token)
	if err != nil {
		t.Fatalf("verifier rejected the issuer's token: %v", err)
	}
	if claims.Issuer != "auth-service" {
		t.Errorf("iss = %q, want %q", claims.Issuer, "auth-service")
	}
}

// TestIssuerAloneDoesNotGateVerification is the trap this change removes,
// asserted from the other side: a verifier that stamps its own name on
// the (nonexistent) tokens it signs must not thereby start demanding that
// name on the tokens it receives. Before the split, this configuration
// rejected every request.
func TestIssuerAloneDoesNotGateVerification(t *testing.T) {
	token := mintFor(t, "auth-service", nil)

	verifier, err := newJWT(Config{
		Secret:       testSecret,
		Issuer:       "service-b", // what it would stamp, if it ever signed
		ValidIssuers: []string{"auth-service"},
		AccessExpire: time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	if _, err := verifier.ParseAccess(token); err != nil {
		t.Fatalf("issuer leaked into verification: %v", err)
	}
}

// TestValidIssuers_AcceptsAnyListedIssuer covers the reason the field is
// a list: renaming an issuer means running both names for one refresh
// window, not taking an outage.
func TestValidIssuers_AcceptsAnyListedIssuer(t *testing.T) {
	verifier, err := newJWT(Config{
		Secret:       testSecret,
		ValidIssuers: []string{"account-old", "account-new"},
		AccessExpire: time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	for _, iss := range []string{"account-old", "account-new"} {
		if _, err := verifier.ParseAccess(mintFor(t, iss, nil)); err != nil {
			t.Errorf("iss %q was rejected during a rename window: %v", iss, err)
		}
	}
}

// TestValidIssuers_RejectsUnlistedAndMissing pins the two failure modes
// to jwt/v5's own sentinels, so a single-entry ValidIssuers is
// indistinguishable from jwt.WithIssuer to any caller that discriminates
// on them with errors.Is.
func TestValidIssuers_RejectsUnlistedAndMissing(t *testing.T) {
	verifier, err := newJWT(Config{
		Secret:       testSecret,
		ValidIssuers: []string{"auth-service"},
		AccessExpire: time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}

	t.Run("unlisted issuer", func(t *testing.T) {
		_, err := verifier.ParseAccess(mintFor(t, "impersonator", nil))
		if !errors.Is(err, jwt.ErrTokenInvalidIssuer) {
			t.Fatalf("err = %v, want ErrTokenInvalidIssuer", err)
		}
	})

	t.Run("no iss claim at all", func(t *testing.T) {
		bare := signWith(t, verifier, Claims{
			UserID:    "u1",
			TokenType: TokenTypeAccess,
			RegisteredClaims: jwt.RegisteredClaims{
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		})
		_, err := verifier.ParseAccess(bare)
		if !errors.Is(err, jwt.ErrTokenRequiredClaimMissing) {
			t.Fatalf("err = %v, want ErrTokenRequiredClaimMissing", err)
		}
	})
}

// TestValidAudiences_VerifyOnlyService mirrors the issuer case: a service
// answers to the audience the minter addresses tokens to, and rejects one
// addressed elsewhere even though the signature is good — which is the
// only thing standing between four services that share an HMAC key.
func TestValidAudiences_VerifyOnlyService(t *testing.T) {
	verifier, err := newJWT(Config{
		Secret:         testSecret,
		ValidAudiences: []string{"service-a"},
		AccessExpire:   time.Hour,
	})
	if err != nil {
		t.Fatalf("newJWT: %v", err)
	}
	if _, err := verifier.ParseAccess(mintFor(t, "auth-service", []string{"service-a"})); err != nil {
		t.Fatalf("token addressed to this service was rejected: %v", err)
	}
	if _, err := verifier.ParseAccess(mintFor(t, "auth-service", []string{"service-b"})); err == nil {
		t.Fatal("accepted a token addressed to another service")
	}
	if _, err := verifier.ParseAccess(mintFor(t, "auth-service", nil)); err == nil {
		t.Fatal("accepted a token carrying no audience at all")
	}
}

// TestIdentityConfig_Rejections covers the configurations that are
// refused at startup rather than guessed at. Every one of them is a
// config that would otherwise produce a uniform 401 with no other
// symptom, which is the hardest failure to diagnose from the outside.
func TestIdentityConfig_Rejections(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantHas string
	}{
		{
			name:    "issuer without valid_issuers",
			cfg:     Config{Secret: testSecret, Issuer: "my-service"},
			wantHas: "valid_issuers is empty",
		},
		{
			name:    "audience without valid_audiences",
			cfg:     Config{Secret: testSecret, Audience: []string{"my-service"}},
			wantHas: "valid_audiences is empty",
		},
		{
			name:    "empty entry in valid_issuers",
			cfg:     Config{Secret: testSecret, ValidIssuers: []string{"a", ""}},
			wantHas: "valid_issuers[1] is empty",
		},
		{
			name:    "empty entry in valid_audiences",
			cfg:     Config{Secret: testSecret, ValidAudiences: []string{""}},
			wantHas: "valid_audiences[0] is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newJWT(tc.cfg)
			if err == nil {
				t.Fatal("accepted a configuration that cannot verify anything")
			}
			if !strings.Contains(err.Error(), tc.wantHas) {
				t.Errorf("error %q does not mention %q", err, tc.wantHas)
			}
		})
	}
}

// TestIdentityConfig_Accepted is the other half: nothing configured at
// all stays legal, because verifying neither claim is a real choice and
// the default for a single-issuer deployment where iss adds nothing.
func TestIdentityConfig_Accepted(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"neither half configured", Config{Secret: testSecret}},
		{"verify only", Config{Secret: testSecret, ValidIssuers: []string{"auth-service"}}},
		{"sign and verify its own", Config{
			Secret: testSecret, Issuer: "svc", ValidIssuers: []string{"svc"},
			Audience: []string{"svc"}, ValidAudiences: []string{"svc"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newJWT(tc.cfg); err != nil {
				t.Fatalf("rejected a legitimate configuration: %v", err)
			}
		})
	}
}
