package auth

import (
	"context"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/aether/response"
)

type contextKeyType struct{}

// bearerPrefix is the RFC 6750 scheme prefix on the Authorization header.
const bearerPrefix = "bearer "

// Middleware returns a Gin middleware that validates the access token,
// parses it with the given JWT instance, and injects Claims into the
// request context.
//
// Only access tokens are accepted. A refresh token presented here is
// rejected even though its signature is valid — it is a session-renewal
// credential, not a request credential, and honouring it would hand a
// week-long bearer token the same reach as a 15-minute one.
//
// When a Store is configured, each request additionally checks whether the
// session or the user has been revoked, which is what makes logout and
// "sign out everywhere" take effect before the access token expires on its
// own. That costs a Store round trip per request; set
// disable_revocation_check to trade it away for a purely stateless check.
func (j *JWT) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		tokenStr := extractToken(c, j.cfg.HeaderName)
		if tokenStr == "" {
			response.AbortErr(c, ErrTokenMissing)
			return
		}

		claims, err := j.ParseAccess(tokenStr)
		if err != nil {
			response.AbortErr(c, err)
			return
		}

		ctx := c.Request.Context()
		if err := j.checkRevocation(ctx, claims); err != nil {
			response.AbortErr(c, err)
			return
		}

		ctx = context.WithValue(ctx, contextKeyType{}, claims)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// checkRevocation consults the Store for session- and user-level
// revocation. A Store that cannot be reached rejects the request unless
// revocation_fail_open is set — an outage should not silently restore
// access to sessions an operator has already killed.
func (j *JWT) checkRevocation(ctx context.Context, claims *Claims) error {
	if j.store == nil || j.cfg.DisableRevocationCheck {
		return nil
	}

	revoked, err := j.revoked(ctx, claims.SessionID, claims.UserID, claimsIssuedAt(claims))
	if err != nil {
		if !j.cfg.RevocationFailOpen {
			// Keep the cause: the client sees the generic sentinel, but a
			// 503 with no reason in the log makes an outage far harder to
			// tell apart from a misconfiguration.
			return aerrors.Wrap(aerrors.CodeServiceUnavail, ErrStoreUnavailable.Message(), err)
		}
		if j.logger != nil {
			j.logger.Error(ctx, "revocation check failed, allowing request (revocation_fail_open)",
				log.F("user_id", claims.UserID),
				log.F("session_id", claims.SessionID),
				log.F("error", err.Error()))
		}
		return nil
	}
	if revoked {
		return ErrTokenRevoked
	}
	return nil
}

// claimsIssuedAt returns the iat claim, or the zero time when absent. A
// token with no iat cannot be placed relative to a revocation cutoff, and
// the zero time makes revokedByCutoff reject it — the safe direction.
func claimsIssuedAt(claims *Claims) time.Time {
	if claims.IssuedAt == nil {
		return time.Time{}
	}
	return claims.IssuedAt.Time
}

// ClaimsFromContext extracts Claims from context. Returns nil if not present.
func ClaimsFromContext(ctx context.Context) *Claims {
	claims, _ := ctx.Value(contextKeyType{}).(*Claims)
	return claims
}

// UserIDFromContext is a convenience helper to extract UserID from context.
func UserIDFromContext(ctx context.Context) string {
	if claims := ClaimsFromContext(ctx); claims != nil {
		return claims.UserID
	}
	return ""
}

// extractToken reads the raw token out of the request.
//
// The standard Authorization header must carry the RFC 6750 "Bearer "
// scheme; anything else is not a bearer credential and is ignored. A
// custom header is a private convention, so the prefix is optional there —
// clients that send it and clients that send the bare token both work.
// Matching is case-insensitive, as RFC 7235 requires of the scheme name.
func extractToken(c *gin.Context, headerName string) string {
	if headerName != "" {
		return strings.TrimSpace(trimBearer(c.GetHeader(headerName)))
	}
	value := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(value) < len(bearerPrefix) || !strings.EqualFold(value[:len(bearerPrefix)], bearerPrefix) {
		return ""
	}
	return strings.TrimSpace(value[len(bearerPrefix):])
}

func trimBearer(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= len(bearerPrefix) && strings.EqualFold(value[:len(bearerPrefix)], bearerPrefix) {
		return value[len(bearerPrefix):]
	}
	return value
}
