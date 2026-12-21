// Package ratelimit provides a Redis-backed distributed RateLimiter for the
// atlas framework, so multiple service replicas share a single quota. Wire it
// with atlas.WithRateLimiter.
package ratelimit

import (
	"context"
	"crypto/tls"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/atlas"
)

// fixedWindow atomically increments a per-key counter, ensures a TTL is set
// (healing any key missing an expiry), and returns {allowed, remaining, pttl_ms}.
//
// This is a fixed-window counter: a client can send up to `limit` requests at
// the very end of one window and `limit` more at the start of the next, i.e. up
// to 2*limit across a window boundary. That is the standard fixed-window
// trade-off; use a smaller window if tighter smoothing is required.
var fixedWindow = redis.NewScript(`
local c = redis.call("INCR", KEYS[1])
local ttl = redis.call("PTTL", KEYS[1])
if c == 1 or ttl < 0 then
    redis.call("PEXPIRE", KEYS[1], ARGV[1])
    ttl = tonumber(ARGV[1])
end
local limit = tonumber(ARGV[2])
local remaining = limit - c
if remaining < 0 then
    remaining = 0
end
if c > limit then
    return {0, 0, ttl}
end
return {1, remaining, ttl}
`)

// Config configures the Redis limiter.
type Config struct {
	Addr      string        `mapstructure:"addr"`
	Username  string        `mapstructure:"username"`
	Password  string        `mapstructure:"password"`
	DB        int           `mapstructure:"db"`
	TLS       bool          `mapstructure:"tls"`
	Rate      int           `mapstructure:"rate"`       // max requests per Window
	Window    time.Duration `mapstructure:"window"`     // fixed window length
	KeyPrefix string        `mapstructure:"key_prefix"` // default "ratelimit:"
}

func buildRedisOptions(cfg Config) *redis.Options {
	opts := &redis.Options{
		Addr:     cfg.Addr,
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.DB,
	}
	if cfg.TLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return opts
}

type limiterMetrics struct {
	once      sync.Once
	decisions metric.Int64Counter
}

func (l *RedisLimiter) record(result string) {
	l.metrics.once.Do(func() {
		meter := otel.Meter("github.com/shiliu-ai/go-atlas/pillar/ratelimit")
		l.metrics.decisions, _ = meter.Int64Counter("ratelimit.decisions",
			metric.WithDescription("Rate-limit decisions by result (allowed|denied|error)"))
	})
	if l.metrics.decisions != nil {
		l.metrics.decisions.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("result", result)))
	}
}

// RedisLimiter is a distributed fixed-window RateLimiter backed by Redis.
// It can be used standalone via Redis/NewWithClient with atlas.WithRateLimiter,
// or registered directly as a standard Pillar via ratelimit.Pillar().
type RedisLimiter struct {
	client     *redis.Client
	ownsClient bool
	rate       int
	window     time.Duration
	windowMS   string // window in ms, precomputed for the Lua ARGV
	keyPrefix  string

	// Pillar option fields (applied during Init).
	injectedClient *redis.Client
	sharedRedis    bool
	logger         log.Logger

	metrics limiterMetrics
}

// Ensure interface compliance.
var _ atlas.DetailedRateLimiter = (*RedisLimiter)(nil)

// Redis constructs a RedisLimiter, dialing its own client from cfg.
func Redis(cfg Config) (*RedisLimiter, error) {
	client := redis.NewClient(buildRedisOptions(cfg))
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ratelimit: redis ping: %w", err)
	}
	l, err := NewWithClient(client, cfg.Rate, cfg.Window, cfg.KeyPrefix)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	l.ownsClient = true // Redis dialed this client, so it owns/closes it.
	return l, nil
}

// NewWithClient constructs a RedisLimiter using an existing client (e.g. the
// one from the cache pillar), so the connection pool is shared.
func NewWithClient(client *redis.Client, rate int, window time.Duration, keyPrefix string) (*RedisLimiter, error) {
	if client == nil {
		return nil, fmt.Errorf("ratelimit: nil redis client")
	}
	if rate <= 0 {
		return nil, fmt.Errorf("ratelimit: rate must be > 0")
	}
	if window < time.Millisecond {
		// The Lua PEXPIRE uses window.Milliseconds(); a sub-ms window truncates
		// to 0, which deletes the key and disables limiting.
		return nil, fmt.Errorf("ratelimit: window must be >= 1ms")
	}
	if keyPrefix == "" {
		keyPrefix = "ratelimit:"
	}
	return &RedisLimiter{
		client:    client,
		rate:      rate,
		window:    window,
		windowMS:  strconv.FormatInt(window.Milliseconds(), 10),
		keyPrefix: keyPrefix,
	}, nil
}

// Allow reports whether the request for key may proceed under the fixed-window
// limit. A Redis error is returned to the caller (the middleware fails open).
func (l *RedisLimiter) Allow(ctx context.Context, key string) (bool, error) {
	d, err := l.AllowDecision(ctx, key)
	return d.Allowed, err
}

// AllowDecision implements atlas.DetailedRateLimiter using the limiter's
// configured default rate and window.
func (l *RedisLimiter) AllowDecision(ctx context.Context, key string) (atlas.RateLimitDecision, error) {
	return l.allowWith(ctx, key, l.rate, l.window, l.windowMS)
}

// AllowLimit evaluates an independent (rate, window) quota against key while
// reusing this limiter's Redis connection pool and key prefix. Use this for
// per-route or per-action limits (e.g. login, SMS OTP, exports).
func (l *RedisLimiter) AllowLimit(ctx context.Context, key string, rate int, window time.Duration) (atlas.RateLimitDecision, error) {
	if rate <= 0 {
		return atlas.RateLimitDecision{}, fmt.Errorf("ratelimit: rate must be > 0")
	}
	if window < time.Millisecond {
		return atlas.RateLimitDecision{}, fmt.Errorf("ratelimit: window must be >= 1ms")
	}
	return l.allowWith(ctx, key, rate, window, strconv.FormatInt(window.Milliseconds(), 10))
}

func (l *RedisLimiter) allowWith(ctx context.Context, key string, rate int, window time.Duration, windowMS string) (atlas.RateLimitDecision, error) {
	if l == nil || l.client == nil {
		return atlas.RateLimitDecision{}, fmt.Errorf("ratelimit: limiter not initialized")
	}
	vals, err := fixedWindow.Run(ctx, l.client,
		[]string{l.keyPrefix + key}, windowMS, rate).Int64Slice()
	if err != nil {
		l.record("error")
		return atlas.RateLimitDecision{}, fmt.Errorf("ratelimit: %w", err)
	}
	if len(vals) < 3 {
		l.record("error")
		return atlas.RateLimitDecision{}, fmt.Errorf("ratelimit: unexpected script reply length %d", len(vals))
	}

	resetAfter := time.Duration(vals[2]) * time.Millisecond
	if resetAfter <= 0 {
		resetAfter = window
	}
	decision := atlas.RateLimitDecision{
		Allowed:    vals[0] == 1,
		Limit:      rate,
		Remaining:  int(vals[1]),
		ResetAfter: resetAfter,
	}
	if decision.Allowed {
		l.record("allowed")
	} else {
		l.record("denied")
	}
	return decision, nil
}

// Close closes the underlying Redis client only if this limiter dialed it
// (via Redis). A client injected through NewWithClient is left to its owner.
func (l *RedisLimiter) Close() error {
	if l.ownsClient {
		return l.client.Close()
	}
	return nil
}
