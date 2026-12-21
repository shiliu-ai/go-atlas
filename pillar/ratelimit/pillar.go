package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/atlas"
)

// Option configures the ratelimit Pillar.
type Option func(*RedisLimiter)

// WithRedisClient backs the limiter with an existing Redis client, sharing its
// connection pool instead of dialing a new one. The client is not closed on Stop.
func WithRedisClient(client *redis.Client) Option {
	return func(l *RedisLimiter) { l.injectedClient = client }
}

type redisClientProvider interface {
	atlas.Pillar
	Client() *redis.Client
}

// WithSharedRedis reuses the Redis client from an already initialized Redis
// Pillar (such as cache.Pillar()), sharing its connection pool instead of
// dialing a new one. The Redis Pillar must be registered before
// ratelimit.Pillar() in atlas.New(); otherwise Init returns an error.
// Ignored when WithRedisClient is set.
func WithSharedRedis() Option {
	return func(l *RedisLimiter) { l.sharedRedis = true }
}

// Pillar returns an atlas.Option that registers the distributed ratelimit Pillar.
// It automatically plugs into Atlas's rate-limit middleware via RateLimiterProvider.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		l := &RedisLimiter{}
		for _, opt := range opts {
			opt(l)
		}
		a.Register(l)
	}
}

// Of retrieves the RedisLimiter from an Atlas instance.
func Of(a *atlas.Atlas) *RedisLimiter {
	return atlas.Use[*RedisLimiter](a)
}

var (
	_ atlas.Pillar              = (*RedisLimiter)(nil)
	_ atlas.HealthChecker       = (*RedisLimiter)(nil)
	_ atlas.RateLimiterProvider = (*RedisLimiter)(nil)
)

// Name returns the pillar name.
func (l *RedisLimiter) Name() string { return "ratelimit" }

// Init loads configuration from the "ratelimit" section (falling back to
// "middleware.rate_limit" for rate/window when omitted) and initializes the
// Redis-backed limiter.
func (l *RedisLimiter) Init(core *atlas.Core) error {
	var cfg Config
	if err := core.Unmarshal("ratelimit", &cfg); err != nil {
		if !errors.Is(err, atlas.ErrConfigNotFound) {
			return fmt.Errorf("ratelimit: %w", err)
		}
	}

	// Allow services to configure rate/window once under middleware.rate_limit
	// when switching from local to distributed limiting.
	if cfg.Rate == 0 || cfg.Window == 0 {
		var mwCfg struct {
			Rate   int           `mapstructure:"rate"`
			Window time.Duration `mapstructure:"window"`
		}
		if err := core.Unmarshal("middleware.rate_limit", &mwCfg); err == nil {
			if cfg.Rate == 0 {
				cfg.Rate = mwCfg.Rate
			}
			if cfg.Window == 0 {
				cfg.Window = mwCfg.Window
			}
		}
	}

	client := l.injectedClient
	if client == nil && l.sharedRedis {
		provider, ok := atlas.TryResolve[redisClientProvider](core)
		if !ok || provider.Client() == nil {
			return fmt.Errorf("ratelimit: WithSharedRedis requires a Redis pillar (e.g. cache.Pillar()) registered before ratelimit.Pillar()")
		}
		client = provider.Client()
	}

	var (
		initialized *RedisLimiter
		err         error
	)
	if client != nil {
		if cfg.Addr != "" {
			if logger := core.Logger("ratelimit"); logger != nil {
				logger.Warn(context.Background(),
					"ratelimit: ratelimit.addr config is ignored because a Redis client was injected in code",
					log.F("configured_addr", cfg.Addr))
			}
		}
		initialized, err = NewWithClient(client, cfg.Rate, cfg.Window, cfg.KeyPrefix)
	} else {
		if cfg.Addr == "" {
			return fmt.Errorf("ratelimit: addr is required (or pass WithSharedRedis / WithRedisClient)")
		}
		initialized, err = Redis(cfg)
	}
	if err != nil {
		return err
	}

	l.client = initialized.client
	l.ownsClient = initialized.ownsClient
	l.rate = initialized.rate
	l.window = initialized.window
	l.windowMS = initialized.windowMS
	l.keyPrefix = initialized.keyPrefix
	l.logger = core.Logger("ratelimit")
	return nil
}

// Stop closes the Redis client if owned by this Pillar.
func (l *RedisLimiter) Stop(_ context.Context) error {
	return l.Close()
}

// Health verifies connectivity to Redis.
func (l *RedisLimiter) Health(ctx context.Context) error {
	if l.client == nil {
		return fmt.Errorf("ratelimit: not initialized")
	}
	return l.client.Ping(ctx).Err()
}

// RateLimiter satisfies atlas.RateLimiterProvider so Atlas wires this Pillar
// into the global rate-limit middleware automatically.
func (l *RedisLimiter) RateLimiter() atlas.RateLimiter {
	return l
}
