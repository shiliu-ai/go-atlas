package ratelimit

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/aether/response"
	"github.com/shiliu-ai/go-atlas/atlas"
)

const defaultMiddlewareTimeout = time.Second

// KeyFunc extracts the rate-limit subject from an HTTP request (such as client
// IP, authenticated user ID, tenant ID, or API key). Returning an empty string
// bypasses rate limiting for that request.
type KeyFunc func(c *gin.Context) string

// ByIP keys requests by c.ClientIP().
func ByIP() KeyFunc {
	return func(c *gin.Context) string {
		return c.ClientIP()
	}
}

// ByHeader keys requests by the trimmed value of header (e.g. "X-API-Key"),
// falling back to c.ClientIP() when the header is missing or blank.
func ByHeader(header string) KeyFunc {
	return func(c *gin.Context) string {
		if v := strings.TrimSpace(c.GetHeader(header)); v != "" {
			return v
		}
		return c.ClientIP()
	}
}

type routeConfig struct {
	keyFn   KeyFunc
	scope   string
	timeout time.Duration
	logger  log.Logger
}

// RouteOption configures a route-level rate-limit middleware.
type RouteOption func(*routeConfig)

// WithKeyFunc overrides the subject extractor (defaults to ByIP()).
func WithKeyFunc(fn KeyFunc) RouteOption {
	return func(cfg *routeConfig) {
		if fn != nil {
			cfg.keyFn = fn
		}
	}
}

// WithScope sets an explicit namespace for the rate-limit key instead of the
// default matched route template ("METHOD:FullPath"). Use the same scope across
// multiple routes when they should share one quota bucket.
func WithScope(scope string) RouteOption {
	return func(cfg *routeConfig) {
		cfg.scope = scope
	}
}

// WithTimeout bounds each Redis check so a slow backend fails open quickly.
// Defaults to 1s.
func WithTimeout(d time.Duration) RouteOption {
	return func(cfg *routeConfig) {
		if d > 0 {
			cfg.timeout = d
		}
	}
}

// WithLogger overrides the logger used for backend fail-open warnings.
func WithLogger(l log.Logger) RouteOption {
	return func(cfg *routeConfig) {
		if l != nil {
			cfg.logger = l
		}
	}
}

// Middleware returns a Gin middleware enforcing rate requests per window using
// this RedisLimiter's connection pool. It emits X-RateLimit-* headers on every
// evaluated request and RFC 9110 Retry-After on 429 responses, failing open if
// Redis errors or times out.
//
// Panics if l is nil, rate <= 0, or window < 1ms so misconfigured routes fail
// fast at startup.
func (l *RedisLimiter) Middleware(rate int, window time.Duration, opts ...RouteOption) gin.HandlerFunc {
	if l == nil {
		panic("ratelimit: nil RedisLimiter")
	}
	if rate <= 0 {
		panic(fmt.Sprintf("ratelimit: middleware rate must be > 0 (got %d)", rate))
	}
	if window < time.Millisecond {
		panic(fmt.Sprintf("ratelimit: middleware window must be >= 1ms (got %v)", window))
	}

	cfg := routeConfig{
		keyFn:   ByIP(),
		timeout: defaultMiddlewareTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return func(c *gin.Context) {
		subject := cfg.keyFn(c)
		if subject == "" {
			c.Next()
			return
		}

		var key string
		if cfg.scope != "" {
			key = "scope:" + cfg.scope + ":" + subject
		} else {
			method := ""
			route := c.FullPath()
			if c.Request != nil {
				method = c.Request.Method
				if route == "" && c.Request.URL != nil {
					route = c.Request.URL.Path
				}
			}
			key = "route:" + method + ":" + route + ":" + subject
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), cfg.timeout)
		defer cancel()

		decision, err := l.AllowLimit(ctx, key, rate, window)
		if err != nil {
			logger := cfg.logger
			if logger == nil {
				logger = l.logger
			}
			if logger == nil {
				logger = log.Global()
			}
			logger.Warn(c.Request.Context(), "route rate limiter backend error, failing open",
				log.F("error", err))
			c.Next()
			return
		}

		atlas.WriteRateLimitHeaders(c.Writer, decision)
		if !decision.Allowed {
			response.Fail(c, errors.CodeTooManyRequests, "rate limit exceeded")
			c.Abort()
			return
		}
		c.Next()
	}
}
