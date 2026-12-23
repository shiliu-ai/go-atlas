package atlas

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/i18n"
	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/aether/response"
	"github.com/shiliu-ai/go-atlas/internal/redact"
)

// --- Middleware setup ---

// setupMiddleware assembles the global Gin middleware stack:
//  1. Recovery (outermost — catches panics from every layer below)
//  2. Early Pillar middleware (PreMiddlewareProvider, e.g. telemetry/otelgin,
//     so downstream RequestID, Logging, CORS, and RateLimit all execute inside
//     the active trace span and are captured by HTTP RED metrics)
//  3. Core defaults (RequestID, I18n, Logging, CORS, RateLimit if configured)
//  4. Standard Pillar middleware (MiddlewareProvider, e.g. serviceclient)
//  5. User custom middleware (WithMiddleware)
func (a *Atlas) setupMiddleware() error {
	if !a.skipDefaultMW {
		a.srv.engine.Use(recoveryMiddleware(a.logger))
	}

	// Early Pillar middleware (runs after Recovery, before Logging/CORS/RateLimit).
	for _, p := range a.registry.Pillars() {
		if pmp, ok := p.(PreMiddlewareProvider); ok {
			if mw := pmp.PreMiddleware(); len(mw) > 0 {
				a.srv.engine.Use(mw...)
			}
		}
	}

	if !a.skipDefaultMW {
		mw, err := a.coreMiddleware()
		if err != nil {
			return err
		}
		a.srv.engine.Use(mw...)
	}

	// Standard Pillar middleware (skip Pillars already mounted via PreMiddlewareProvider).
	for _, p := range a.registry.Pillars() {
		if _, isPre := p.(PreMiddlewareProvider); isPre {
			continue
		}
		if mp, ok := p.(MiddlewareProvider); ok {
			if mw := mp.Middleware(); len(mw) > 0 {
				a.srv.engine.Use(mw...)
			}
		}
	}

	// User custom middleware.
	if len(a.extraMiddleware) > 0 {
		a.srv.engine.Use(a.extraMiddleware...)
	}
	return nil
}

// coreMiddleware returns the default middleware chain after Recovery and early
// Pillar middleware.
func (a *Atlas) coreMiddleware() ([]gin.HandlerFunc, error) {
	mw := []gin.HandlerFunc{
		requestIDMiddleware(),
		i18n.Middleware(a.i18nBundle),
		loggingMiddleware(a.logger),
	}

	// CORS: normalize with defaults and validate against unsafe wildcard+credentials.
	corsCfg, err := validateCORSConfig(a.coreCfg.Middleware.CORS)
	if err != nil {
		return nil, err
	}
	mw = append(mw, corsMiddleware(corsCfg))

	// Rate limit: prefer an explicitly injected limiter (WithRateLimiter), then
	// a RateLimiterProvider Pillar (e.g. ratelimit.Pillar()), else fall back to
	// the local in-memory limiter when middleware.rate_limit is configured.
	var limiter RateLimiter
	if a.rateLimiter != nil {
		limiter = a.rateLimiter
	} else {
		for _, p := range a.registry.Pillars() {
			if rlp, ok := p.(RateLimiterProvider); ok {
				if rl := rlp.RateLimiter(); rl != nil {
					limiter = rl
					break
				}
			}
		}
	}
	if limiter == nil && a.coreCfg.Middleware.RateLimit.Rate > 0 {
		window := a.coreCfg.Middleware.RateLimit.Window
		if window <= 0 {
			// A zero window would reset the bucket every request (allow all).
			// Default to 1 minute and warn rather than silently disable limiting.
			window = time.Minute
			a.logger.Warn(context.Background(), "rate_limit.window unset or <=0; defaulting to 1m",
				log.F("rate", a.coreCfg.Middleware.RateLimit.Rate))
		}
		store := &memStore{
			buckets: make(map[string]*rlBucket),
			rate:    a.coreCfg.Middleware.RateLimit.Rate,
			window:  window,
			done:    make(chan struct{}),
		}
		a.rateLimitStore = store
		go store.cleanup()
		limiter = store
	}
	if limiter != nil {
		mw = append(mw, rateLimitMiddleware(limiter, a.logger))
	}

	if a.coreCfg.Server.MaxBodyBytes > 0 {
		mw = append(mw, MaxBodyBytes(a.coreCfg.Server.MaxBodyBytes))
	}

	return mw, nil
}

// MaxBodyBytes returns a Gin middleware that caps the incoming request body at
// limit bytes. Requests declaring a larger Content-Length are rejected
// immediately with 413 Payload Too Large; chunked/streaming bodies are wrapped
// with http.MaxBytesReader so readers (including aether/validate) abort once
// the cap is exceeded. A non-positive limit is a no-op.
func MaxBodyBytes(limit int64) gin.HandlerFunc {
	if limit <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		if c.Request.ContentLength > limit {
			msg := i18n.T(c.Request.Context(), i18n.MsgValidateBodyTooLarge)
			response.AbortErr(c, errors.New(errors.Code(http.StatusRequestEntityTooLarge), msg))
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}

// DisableWriteDeadline returns a Gin middleware that clears the HTTP server's
// per-connection WriteTimeout for the current request via
// http.ResponseController.SetWriteDeadline. Mount it on long-lived streaming
// routes (SSE, AI token streaming, large file downloads) so the global
// server.write_timeout does not terminate responses mid-stream.
func DisableWriteDeadline() gin.HandlerFunc {
	return func(c *gin.Context) {
		_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Time{})
		c.Next()
	}
}

// --- Recovery middleware ---

// sensitiveHeaders are redacted from the request dump on panic so credentials
// never land in logs.
var sensitiveHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"Set-Cookie",
	"X-Authorization-Token",
	"X-Auth-Token",
	"X-Access-Token",
	"X-Api-Key",
	"Api-Key",
	"X-Amz-Security-Token",
	"X-Csrf-Token",
	"X-Xsrf-Token",
}

// redactedRequestDump dumps a request (headers only, no body) for panic logging
// with sensitive headers and query parameters redacted. It clones the request so
// the original is untouched. Returns "" for a nil request or on dump error.
func redactedRequestDump(r *http.Request) string {
	if r == nil {
		return ""
	}
	safe := r.Clone(r.Context())
	for _, h := range sensitiveHeaders {
		if safe.Header.Get(h) != "" {
			safe.Header.Set(h, "[REDACTED]")
		}
	}
	// r.Clone deep-copies the URL, so mutating the query here can't affect the
	// live request.
	if safe.URL != nil && safe.URL.RawQuery != "" {
		redactedQuery := redact.RawQuery(safe.URL.RawQuery)
		if redactedQuery != safe.URL.RawQuery {
			safe.URL.RawQuery = redactedQuery
			// DumpRequest renders the request line from RequestURI when set (it is
			// on server-side requests), so rebuild it from the redacted URL.
			safe.RequestURI = safe.URL.RequestURI()
		}
	}
	dump, err := httputil.DumpRequest(safe, false)
	if err != nil {
		return ""
	}
	return string(dump)
}

// recoveryMiddleware recovers from panics and logs the stack trace.
func recoveryMiddleware(logger log.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				stack := string(debug.Stack())

				// Capture the request for debugging, with sensitive headers
				// redacted so credentials never land in logs.
				reqDump := redactedRequestDump(c.Request)

				fields := []log.Field{
					log.F("error", r),
					log.F("stack", stack),
				}
				if reqDump != "" {
					fields = append(fields, log.F("request", reqDump))
				}

				ctx := context.Background()
				if c.Request != nil {
					ctx = c.Request.Context()
				}
				logger.Error(ctx, "panic recovered", fields...)
				c.AbortWithStatusJSON(http.StatusInternalServerError,
					response.NewR(c, int(errors.CodeInternal), "internal server error", nil),
				)
			}
		}()
		c.Next()
	}
}

// --- RequestID middleware ---

const headerRequestID = "X-Request-ID"

// requestIDMiddleware injects a unique request ID into context and response header.
func requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := c.GetHeader(headerRequestID)
		if requestID == "" {
			requestID = uuid.New().String()
			// Populate the incoming request header so downstream middleware
			// (such as serviceclient.ForwardHeaders) propagates edge-generated
			// request IDs across service boundaries.
			c.Request.Header.Set(headerRequestID, requestID)
		}
		c.Header(headerRequestID, requestID)

		ctx := log.WithRequestID(c.Request.Context(), requestID)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// --- Logging middleware ---

// loggingMiddleware logs each HTTP request with duration, status, method, and
// any error attached via response.Err / c.Error as a single consolidated entry.
func loggingMiddleware(logger log.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path
		raw := c.Request.URL.RawQuery

		response.MarkManagedLogging(c)
		c.Next()

		if raw != "" {
			path = path + "?" + redact.RawQuery(raw)
		}

		latency := time.Since(start)
		status := c.Writer.Status()

		fields := []log.Field{
			log.F("status", status),
			log.F("method", c.Request.Method),
			log.F("path", path),
			log.F("latency_ms", float64(latency)/float64(time.Millisecond)),
			log.F("ip", c.ClientIP()),
		}

		if len(c.Errors) > 0 {
			last := c.Errors.Last().Err
			if ae := errors.FromError(last); ae != nil {
				fields = append(fields, log.F("code", ae.Code()))
			}
			if len(c.Errors) == 1 {
				fields = append(fields, log.F("error", last.Error()))
			} else {
				fields = append(fields, log.F("error", c.Errors.String()))
			}
		}

		ctx := c.Request.Context()
		switch {
		case status >= 500:
			logger.Error(ctx, "server error", fields...)
		case status >= 400:
			logger.Warn(ctx, "client error", fields...)
		case len(c.Errors) > 0:
			logger.Warn(ctx, "business error", fields...)
		default:
			logger.Info(ctx, "request", fields...)
		}
	}
}

// --- CORS middleware ---

// corsConfig holds CORS configuration.
type corsConfig struct {
	AllowOrigins     []string `mapstructure:"allow_origins"`
	AllowMethods     []string `mapstructure:"allow_methods"`
	AllowHeaders     []string `mapstructure:"allow_headers"`
	ExposeHeaders    []string `mapstructure:"expose_headers"`
	AllowCredentials bool     `mapstructure:"allow_credentials"`
	MaxAge           int      `mapstructure:"max_age"`
}

// defaultCORSConfig returns a permissive CORS config for development.
// AllowCredentials is false by default; combining "*" with credentials is
// forbidden by the Fetch standard and rejected at startup.
func defaultCORSConfig() corsConfig {
	return corsConfig{
		AllowOrigins:     []string{"*"},
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "X-Request-ID"},
		AllowCredentials: false,
		MaxAge:           86400,
	}
}

// normalizeCORSConfig fills omitted fields from defaults, trims origin entries,
// and panics on unsafe combinations (wildcard origin with allow_credentials: true).
func normalizeCORSConfig(cfg corsConfig) corsConfig {
	out, err := validateCORSConfig(cfg)
	if err != nil {
		panic(err.Error())
	}
	return out
}

// validateCORSConfig fills omitted fields from defaults, trims origin entries,
// and returns an error on unsafe combinations (wildcard origin with
// allow_credentials: true).
func validateCORSConfig(cfg corsConfig) (corsConfig, error) {
	def := defaultCORSConfig()
	if len(cfg.AllowOrigins) == 0 {
		cfg.AllowOrigins = def.AllowOrigins
	} else {
		trimmed := make([]string, 0, len(cfg.AllowOrigins))
		for _, o := range cfg.AllowOrigins {
			if o = strings.TrimSpace(o); o != "" {
				trimmed = append(trimmed, o)
			}
		}
		if len(trimmed) == 0 {
			cfg.AllowOrigins = def.AllowOrigins
		} else {
			cfg.AllowOrigins = trimmed
		}
	}
	if len(cfg.AllowMethods) == 0 {
		cfg.AllowMethods = def.AllowMethods
	}
	if len(cfg.AllowHeaders) == 0 {
		cfg.AllowHeaders = def.AllowHeaders
	}
	if cfg.MaxAge == 0 {
		cfg.MaxAge = def.MaxAge
	}
	if cfg.AllowCredentials {
		for _, o := range cfg.AllowOrigins {
			if o == "*" {
				return corsConfig{}, fmt.Errorf(`atlas: invalid middleware.cors: allow_credentials cannot be true when allow_origins contains "*"`)
			}
		}
	}
	return cfg, nil
}

// corsMiddleware returns a CORS middleware that follows the Fetch standard:
//   - Wildcard ("*") responds with Access-Control-Allow-Origin: * and never
//     sets Access-Control-Allow-Credentials, preventing arbitrary-origin
//     credential reflection.
//   - Explicit allow-listed origins always set Vary: Origin (so caches/CDNs do
//     not mix responses across origins), echo the matched Origin, and set
//     Access-Control-Allow-Credentials only when AllowCredentials is true.
//   - Preflight-only headers (Allow-Methods, Allow-Headers, Max-Age) are sent
//     only on OPTIONS preflight responses.
func corsMiddleware(cfg corsConfig) gin.HandlerFunc {
	allowAll := false
	allowedOrigins := make(map[string]struct{}, len(cfg.AllowOrigins))
	for _, o := range cfg.AllowOrigins {
		if o == "*" {
			allowAll = true
		} else {
			allowedOrigins[o] = struct{}{}
		}
	}
	methodsHeader := strings.Join(cfg.AllowMethods, ",")
	headersHeader := strings.Join(cfg.AllowHeaders, ",")
	exposeHeader := strings.Join(cfg.ExposeHeaders, ",")
	maxAgeHeader := ""
	if cfg.MaxAge > 0 {
		maxAgeHeader = strconv.Itoa(cfg.MaxAge)
	}

	return func(c *gin.Context) {
		// Whenever responses vary by Origin (explicit allow-list), always send
		// Vary: Origin — even for absent or disallowed origins — so shared
		// caches never serve a non-CORS response to a later allowed origin.
		if !allowAll {
			c.Writer.Header().Add("Vary", "Origin")
		}

		origin := c.GetHeader("Origin")
		if origin == "" {
			c.Next()
			return
		}

		if allowAll {
			c.Header("Access-Control-Allow-Origin", "*")
		} else {
			if _, ok := allowedOrigins[origin]; !ok {
				c.Next()
				return
			}
			c.Header("Access-Control-Allow-Origin", origin)
			if cfg.AllowCredentials {
				c.Header("Access-Control-Allow-Credentials", "true")
			}
		}

		if c.Request.Method == http.MethodOptions {
			c.Writer.Header().Add("Vary", "Access-Control-Request-Method")
			c.Writer.Header().Add("Vary", "Access-Control-Request-Headers")
			c.Header("Access-Control-Allow-Methods", methodsHeader)
			c.Header("Access-Control-Allow-Headers", headersHeader)
			if maxAgeHeader != "" {
				c.Header("Access-Control-Max-Age", maxAgeHeader)
			}
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		if exposeHeader != "" {
			c.Header("Access-Control-Expose-Headers", exposeHeader)
		}
		c.Next()
	}
}

// --- Rate limit middleware (in-memory) ---

// rateLimitTimeout bounds each limiter backend call so a hung backend cannot
// pin request goroutines; on timeout the middleware fails open. Var (not const)
// for tests.
var rateLimitTimeout = time.Second

// RateLimiter reports whether a request identified by key may proceed.
// Implementations may be local (in-process) or distributed (e.g. Redis via
// pillar/ratelimit). Inject a distributed limiter with atlas.WithRateLimiter.
type RateLimiter interface {
	Allow(ctx context.Context, key string) (bool, error)
}

// RateLimitDecision carries the full outcome of a rate-limit check so HTTP
// middleware can emit RFC 9110 Retry-After and X-RateLimit-* response headers.
type RateLimitDecision struct {
	Allowed    bool
	Limit      int
	Remaining  int
	ResetAfter time.Duration
}

// DetailedRateLimiter is an optional extension of RateLimiter that exposes
// quota metadata (limit, remaining budget, and reset duration) for HTTP headers.
type DetailedRateLimiter interface {
	RateLimiter
	AllowDecision(ctx context.Context, key string) (RateLimitDecision, error)
}

func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	secs := (d + time.Second - 1) / time.Second
	if secs < 1 {
		return 1
	}
	return int64(secs)
}

// WriteRateLimitHeaders writes standard X-RateLimit-* headers (when Limit > 0)
// and RFC 9110 Retry-After (when the request is denied and ResetAfter > 0).
func WriteRateLimitHeaders(w http.ResponseWriter, d RateLimitDecision) {
	if w == nil {
		return
	}
	h := w.Header()
	if d.Limit > 0 {
		h.Set("X-RateLimit-Limit", strconv.Itoa(d.Limit))
		rem := d.Remaining
		if rem < 0 {
			rem = 0
		}
		h.Set("X-RateLimit-Remaining", strconv.Itoa(rem))
		if resetSec := ceilSeconds(d.ResetAfter); resetSec > 0 {
			h.Set("X-RateLimit-Reset", strconv.FormatInt(resetSec, 10))
		}
	}
	if !d.Allowed {
		if retrySec := ceilSeconds(d.ResetAfter); retrySec > 0 {
			h.Set("Retry-After", strconv.FormatInt(retrySec, 10))
		}
	}
}

// rateLimitMiddleware limits requests using the given RateLimiter, keyed by
// client IP. If the limiter backend errors it fails open (allows the request)
// so an unavailable backend cannot take down the service.
func rateLimitMiddleware(limiter RateLimiter, logger log.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), rateLimitTimeout)
		defer cancel()

		var (
			allowed bool
			err     error
		)
		if dl, ok := limiter.(DetailedRateLimiter); ok {
			var decision RateLimitDecision
			decision, err = dl.AllowDecision(ctx, c.ClientIP())
			if err == nil {
				WriteRateLimitHeaders(c.Writer, decision)
				allowed = decision.Allowed
			}
		} else {
			allowed, err = limiter.Allow(ctx, c.ClientIP())
		}
		if err != nil {
			logger.Warn(c.Request.Context(), "rate limiter backend error, failing open",
				log.F("error", err))
			c.Next()
			return
		}
		if !allowed {
			response.Fail(c, errors.CodeTooManyRequests, "rate limit exceeded")
			c.Abort()
			return
		}
		c.Next()
	}
}

type rlBucket struct {
	tokens    int
	lastReset time.Time
}

type memStore struct {
	mu       sync.Mutex
	buckets  map[string]*rlBucket
	rate     int
	window   time.Duration
	done     chan struct{}
	stopOnce sync.Once
}

// Ensure memStore satisfies DetailedRateLimiter.
var _ DetailedRateLimiter = (*memStore)(nil)

// Allow implements RateLimiter for the local in-memory store (never errors).
func (s *memStore) Allow(ctx context.Context, key string) (bool, error) {
	d, err := s.AllowDecision(ctx, key)
	return d.Allowed, err
}

// maxMemRateLimitBuckets caps the in-memory rate-limit map size to prevent
// unbounded memory growth under IP-spoofing or DDoS floods. Var for tests.
var maxMemRateLimitBuckets = 100_000

// AllowDecision implements DetailedRateLimiter for the local in-memory store.
func (s *memStore) AllowDecision(_ context.Context, key string) (RateLimitDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	b, ok := s.buckets[key]
	if !ok {
		if len(s.buckets) >= maxMemRateLimitBuckets {
			for k, existing := range s.buckets {
				if now.Sub(existing.lastReset) >= s.window {
					delete(s.buckets, k)
				}
			}
			if len(s.buckets) >= maxMemRateLimitBuckets {
				return RateLimitDecision{
					Allowed:    false,
					Limit:      s.rate,
					Remaining:  0,
					ResetAfter: s.window,
				}, nil
			}
		}
	}
	if !ok || now.Sub(b.lastReset) >= s.window {
		rem := s.rate - 1
		if rem < 0 {
			rem = 0
		}
		s.buckets[key] = &rlBucket{tokens: rem, lastReset: now}
		return RateLimitDecision{
			Allowed:    true,
			Limit:      s.rate,
			Remaining:  rem,
			ResetAfter: s.window,
		}, nil
	}

	resetAfter := s.window - now.Sub(b.lastReset)
	if resetAfter < 0 {
		resetAfter = 0
	}
	if b.tokens > 0 {
		b.tokens--
		return RateLimitDecision{
			Allowed:    true,
			Limit:      s.rate,
			Remaining:  b.tokens,
			ResetAfter: resetAfter,
		}, nil
	}
	return RateLimitDecision{
		Allowed:    false,
		Limit:      s.rate,
		Remaining:  0,
		ResetAfter: resetAfter,
	}, nil
}

func (s *memStore) cleanup() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.mu.Lock()
			now := time.Now()
			for k, b := range s.buckets {
				if now.Sub(b.lastReset) > s.window*2 {
					delete(s.buckets, k)
				}
			}
			s.mu.Unlock()
		}
	}
}

// stop terminates the cleanup goroutine. Safe to call more than once.
func (s *memStore) stop() {
	s.stopOnce.Do(func() { close(s.done) })
}
