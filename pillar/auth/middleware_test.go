package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

// serve runs one request through the auth middleware and reports the
// status code the handler chain produced.
func serve(t *testing.T, j *JWT, header, value string) int {
	t.Helper()
	r := gin.New()
	r.GET("/protected", j.Middleware(), func(c *gin.Context) {
		c.String(http.StatusOK, UserIDFromContext(c.Request.Context()))
	})

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	if header != "" {
		req.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// TestMiddleware_RejectsRefreshToken is the regression test for the
// headline issue: a refresh token has a valid signature and a valid exp,
// so before the typ claim existed it authenticated requests just like an
// access token — handing every request path a credential that lives for a
// week instead of fifteen minutes.
func TestMiddleware_RejectsRefreshToken(t *testing.T) {
	j, _ := newStoredJWT(t)
	pair, err := j.GeneratePair(context.Background(), "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}

	if code := serve(t, j, "Authorization", "Bearer "+pair.RefreshToken); code != http.StatusUnauthorized {
		t.Fatalf("refresh token as a bearer credential = %d, want 401", code)
	}
	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusOK {
		t.Fatalf("access token = %d, want 200", code)
	}
}

// TestMiddleware_TokenExtraction covers how the token is read off the
// request: the standard header must carry the RFC 6750 scheme, while a
// custom header takes the token with or without it.
func TestMiddleware_TokenExtraction(t *testing.T) {
	j := newTestJWT(t)
	token, err := j.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	custom := newTestJWT(t, func(c *Config) { c.HeaderName = "X-Authorization-Token" })
	customToken, err := custom.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	cases := []struct {
		name   string
		jwt    *JWT
		header string
		value  string
		want   int
	}{
		{"bearer prefix", j, "Authorization", "Bearer " + token, http.StatusOK},
		{"lowercase scheme", j, "Authorization", "bearer " + token, http.StatusOK},
		{"extra whitespace", j, "Authorization", "Bearer   " + token, http.StatusOK},
		{"no header", j, "", "", http.StatusUnauthorized},
		{"empty header", j, "Authorization", "", http.StatusUnauthorized},
		{"missing scheme", j, "Authorization", token, http.StatusUnauthorized},
		{"wrong scheme", j, "Authorization", "Basic " + token, http.StatusUnauthorized},
		{"scheme only", j, "Authorization", "Bearer ", http.StatusUnauthorized},
		// A custom header is a private convention, so both shapes work —
		// previously the prefixed form was passed through verbatim and
		// failed to parse.
		{"custom header, bare", custom, "X-Authorization-Token", customToken, http.StatusOK},
		{"custom header, prefixed", custom, "X-Authorization-Token", "Bearer " + customToken, http.StatusOK},
		{"custom header, wrong header", custom, "Authorization", "Bearer " + customToken, http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code := serve(t, tc.jwt, tc.header, tc.value); code != tc.want {
				t.Fatalf("status = %d, want %d", code, tc.want)
			}
		})
	}
}

// TestMiddleware_HonoursRevocation checks that logout and "sign out
// everywhere" take effect on the request path, not just at refresh time.
func TestMiddleware_HonoursRevocation(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusOK {
		t.Fatalf("fresh access token = %d, want 200", code)
	}

	if err := j.Logout(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("access token after logout = %d, want 401", code)
	}
}

// TestMiddleware_RevocationCheckDisabled documents the trade the config
// knob makes: one fewer store round trip per request, at the cost of a
// revoked session staying usable until its access token expires.
func TestMiddleware_RevocationCheckDisabled(t *testing.T) {
	ctx := context.Background()
	j, _ := newStoredJWT(t)
	j.cfg.DisableRevocationCheck = true

	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if err := j.Logout(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("logout: %v", err)
	}

	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with revocation checks off", code)
	}
	// Refresh still consults the store, so the session cannot be renewed.
	if _, err := j.Refresh(ctx, pair.RefreshToken); !isSentinel(err, ErrTokenRevoked) {
		t.Fatalf("refresh = %v, want ErrTokenRevoked", err)
	}
}

// failingStore stands in for an unreachable Redis.
type failingStore struct{ Store }

func (f failingStore) FamilyRevoked(context.Context, string) (bool, error) {
	return false, errors.New("dial tcp: connection refused")
}

func (f failingStore) UserRevokedAt(context.Context, string) (time.Time, error) {
	return time.Time{}, errors.New("dial tcp: connection refused")
}

// TestMiddleware_StoreOutage covers both sides of revocation_fail_open. The
// default is closed: an outage must not quietly restore access to sessions
// an operator has already killed.
func TestMiddleware_StoreOutage(t *testing.T) {
	ctx := context.Background()
	j, store := newStoredJWT(t)
	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	j.store = failingStore{store}

	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusServiceUnavailable {
		t.Fatalf("status during a store outage = %d, want 503", code)
	}

	j.cfg.RevocationFailOpen = true
	if code := serve(t, j, "Authorization", "Bearer "+pair.AccessToken); code != http.StatusOK {
		t.Fatalf("status with revocation_fail_open = %d, want 200", code)
	}
}

// TestMiddleware_InjectsClaims checks the context plumbing the handlers
// downstream rely on.
func TestMiddleware_InjectsClaims(t *testing.T) {
	j := newTestJWT(t)
	token, err := j.GenerateAccess("u42", map[string]any{"role": "admin"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	r := gin.New()
	var got *Claims
	r.GET("/protected", j.Middleware(), func(c *gin.Context) {
		got = ClaimsFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(httptest.NewRecorder(), req)

	if got == nil {
		t.Fatal("no claims in the request context")
	}
	if got.UserID != "u42" || got.Metadata["role"] != "admin" {
		t.Fatalf("claims = %+v, want u42/admin", got)
	}
	if ClaimsFromContext(context.Background()) != nil {
		t.Fatal("ClaimsFromContext on a bare context returned claims")
	}
	if UserIDFromContext(context.Background()) != "" {
		t.Fatal("UserIDFromContext on a bare context returned a user id")
	}
}
