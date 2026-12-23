package atlas

import (
	"context"
	"reflect"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// Option configures the Atlas instance before initialization.
type Option func(*Atlas)

// WithConfigName sets the config file name (without extension). Default: "config".
func WithConfigName(name string) Option {
	return func(a *Atlas) { a.configName = name }
}

// WithConfigPaths sets the directories to search for the config file.
// Default: ["."].
func WithConfigPaths(paths ...string) Option {
	return func(a *Atlas) { a.configPaths = paths }
}

// WithEnvPrefix sets the environment variable prefix. Default: "APP".
func WithEnvPrefix(prefix string) Option {
	return func(a *Atlas) { a.envPrefix = prefix }
}

// WithStrictConfig makes unrecognized keys inside decoded configuration
// sections (core sections, Pillar sections, and Atlas.Unmarshal targets) fail
// fast with ErrUnusedConfigKey instead of logging a warning.
func WithStrictConfig() Option {
	return func(a *Atlas) { a.strictConfig = true }
}

// WithLogger overrides the auto-created logger.
func WithLogger(l log.Logger) Option {
	return func(a *Atlas) { a.logger = l }
}

// WithMiddleware appends additional Gin middleware to the default stack.
func WithMiddleware(mw ...gin.HandlerFunc) Option {
	return func(a *Atlas) { a.extraMiddleware = append(a.extraMiddleware, mw...) }
}

// WithoutDefaultMiddleware disables all default middleware registration.
// Useful when the service wants full control over middleware ordering.
func WithoutDefaultMiddleware() Option {
	return func(a *Atlas) { a.skipDefaultMW = true }
}

// WithRateLimiter injects a custom RateLimiter (for example a distributed
// Redis limiter from pillar/ratelimit). When set it replaces the default
// in-memory limiter, and rate limiting is enabled regardless of the
// middleware.rate_limit config.
func WithRateLimiter(rl RateLimiter) Option {
	return func(a *Atlas) {
		// Ignore nil / typed-nil (e.g. a nil *RedisLimiter) so a mis-wired
		// limiter falls back to config instead of panicking on first request.
		if rl == nil {
			return
		}
		if v := reflect.ValueOf(rl); v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		a.rateLimiter = rl
	}
}

// WithOnStart registers a lightweight background hook executed when Run starts.
func WithOnStart(fn func(ctx context.Context) error) Option {
	return func(a *Atlas) { a.OnStart(fn) }
}

// WithOnStop registers a lightweight shutdown hook executed in reverse order
// after the HTTP server stops and before Pillars stop.
func WithOnStop(fn func(ctx context.Context) error) Option {
	return func(a *Atlas) { a.OnStop(fn) }
}
