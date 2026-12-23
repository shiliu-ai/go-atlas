package serviceclient

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// contextKeyType is an unexported type used for context values.
type contextKeyType int

const headersKey contextKeyType = iota

// headersToForward lists the headers that are automatically propagated
// from incoming requests to outgoing service calls.
var headersToForward = []string{
	"Authorization",
	"Accept-Language",
	"X-Request-ID",
	"X-Trace-ID",
}

// ForwardHeaders is a Gin middleware that captures specified headers from
// the incoming request and stores them in context for automatic forwarding
// to downstream service calls.
//
// Usage:
//
//	router.Use(serviceclient.ForwardHeaders())
//
// This middleware should be placed after authentication middleware so that
// the Authorization header is present. It is automatically applied when
// using atlas's default middleware stack with services configured.
func ForwardHeaders(extra ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		headers := make(http.Header)
		for _, key := range headersToForward {
			if v := c.GetHeader(key); v != "" {
				headers.Set(key, v)
			}
		}
		for _, key := range extra {
			if v := c.GetHeader(key); v != "" {
				headers.Set(key, v)
			}
		}
		if headers.Get("X-Request-ID") == "" {
			if reqID := log.RequestIDFromContext(c.Request.Context()); reqID != "" {
				headers.Set("X-Request-ID", reqID)
			}
		}
		ctx := context.WithValue(c.Request.Context(), headersKey, headers)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// WithHeaders returns a new context carrying the given headers for forwarding.
// This is useful for programmatic service calls outside of Gin handlers
// (e.g. cron jobs, message consumers).
func WithHeaders(ctx context.Context, headers http.Header) context.Context {
	return context.WithValue(ctx, headersKey, headers)
}

// forwardHeaders copies stored headers from context into the outgoing request.
// Uses Add instead of Set to preserve multi-value headers. When forwardAuth is
// false, Authorization is withheld to avoid leaking credentials to lower-trust
// upstreams.
func forwardHeaders(ctx context.Context, req *http.Request, forwardAuth bool) {
	stored, ok := ctx.Value(headersKey).(http.Header)
	if !ok {
		return
	}
	for key, vals := range stored {
		if !forwardAuth && http.CanonicalHeaderKey(key) == "Authorization" {
			continue
		}
		for _, v := range vals {
			req.Header.Add(key, v)
		}
	}
}
