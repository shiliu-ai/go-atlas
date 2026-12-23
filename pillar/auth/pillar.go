package auth

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/atlas"
)

// Pillar returns an atlas.Option that registers the auth Pillar.
//
// Without a Store the Pillar issues and validates tokens but keeps no
// server-side state, which means no refresh rotation, no replay detection
// and no way to revoke a session before it expires. Configure one under
// auth.store, or inject it with WithStore or WithRedisClient.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		j := &JWT{}
		for _, opt := range opts {
			opt(j)
		}
		a.Register(j)
	}
}

// Of retrieves the JWT from an Atlas instance.
func Of(a *atlas.Atlas) *JWT {
	return atlas.Use[*JWT](a)
}

// Option configures the auth Pillar.
type Option func(*JWT)

// WithStore injects the Store that holds refresh-token state, overriding
// the auth.store config section. Use it to back sessions with something
// other than Redis — a database table, an in-process MemoryStore for a
// single-instance service, or a fake in tests.
func WithStore(s Store) Option {
	return func(j *JWT) { j.store = s }
}

// WithRedisClient backs sessions with a Redis Store built on an existing
// client, so an already-open connection pool is shared rather than a
// second one dialled. The client is not closed by this Pillar — its owner
// keeps that responsibility. Takes precedence over the auth.store config
// section; ignored when WithStore is set.
func WithRedisClient(client *redis.Client) Option {
	return func(j *JWT) { j.redisClient = client }
}

// redisClientProvider is satisfied structurally by *cache.RedisCache (and any
// custom Redis Pillar exposing Client()), allowing auth to reuse an already
// initialized Redis pool without importing pillar/cache.
type redisClientProvider interface {
	atlas.Pillar
	Client() *redis.Client
}

// WithSharedRedis backs sessions with the Redis client from an already
// initialized Redis Pillar (such as cache.Pillar()), sharing its connection
// pool instead of dialing a second one. The Redis Pillar must be registered
// before auth.Pillar() in atlas.New(); otherwise Init returns an error.
// Ignored when WithStore or WithRedisClient is set.
func WithSharedRedis() Option {
	return func(j *JWT) { j.sharedRedis = true }
}

// WithClaimsLoader registers a hook that re-reads the user's current state
// on every refresh. Without it, the metadata captured at login rides along
// through every rotation, so a revoked role or a disabled account keeps
// producing usable access tokens until the refresh token finally expires.
func WithClaimsLoader(loader ClaimsLoader) Option {
	return func(j *JWT) { j.loader = loader }
}

// Ensure interface compliance.
var (
	_ atlas.Pillar        = (*JWT)(nil)
	_ atlas.HealthChecker = (*JWT)(nil)
)

func (j *JWT) Name() string { return "auth" }

func (j *JWT) Init(core *atlas.Core) error {
	var cfg Config
	if err := core.Unmarshal("auth", &cfg); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	initialized, err := newJWT(cfg)
	if err != nil {
		return err
	}
	// Take everything newJWT derived from configuration, then put back the
	// handful of fields the Options set on this instance before Init ran.
	// Copying the config-derived fields one by one instead would silently
	// leave any newly added one nil — the failure would be a panic on the
	// first request, far from the line that caused it.
	store, client, sharedRedis, loader := j.store, j.redisClient, j.sharedRedis, j.loader
	*j = *initialized
	j.store, j.redisClient, j.sharedRedis, j.loader = store, client, sharedRedis, loader
	j.logger = core.Logger("auth")

	if j.store == nil && j.redisClient == nil && j.sharedRedis {
		provider, ok := atlas.TryResolve[redisClientProvider](core)
		if !ok || provider.Client() == nil {
			return fmt.Errorf("auth: WithSharedRedis requires a Redis pillar (e.g. cache.Pillar()) registered before auth.Pillar()")
		}
		j.redisClient = provider.Client()
	}

	// Precedence: an injected Store, then an injected client, then config.
	// Say so out loud when both are present — an operator who configured
	// auth.store and then had it silently ignored by an option in code has
	// no way to tell from the outside.
	if j.cfg.Store.Driver != "" && j.cfg.Store.Driver != StoreDriverNone &&
		(j.store != nil || j.redisClient != nil) && j.logger != nil {
		j.logger.Warn(context.Background(),
			"auth: auth.store config is ignored because a store was injected in code",
			log.F("configured_driver", j.cfg.Store.Driver))
	}

	switch {
	case j.store != nil:
	case j.redisClient != nil:
		prefix := j.cfg.Store.KeyPrefix
		var opts []RedisStoreOption
		if prefix != "" {
			opts = append(opts, WithKeyPrefix(prefix))
		}
		j.store = NewRedisStore(j.redisClient, opts...)
	default:
		store, owned, err := buildStore(j.cfg.Store)
		if err != nil {
			return err
		}
		// Only a client this Pillar dialled is one this Pillar may close.
		j.store, j.ownedClient = store, owned
	}

	if j.logger != nil {
		switch {
		case j.store == nil:
			j.logger.Warn(context.Background(),
				"auth: no token store configured — refresh rotation, replay detection and revocation are disabled; "+
					"set auth.store.driver, or pass auth.WithRedisClient / auth.WithStore")
		case isMemoryStore(j.store):
			j.logger.Warn(context.Background(),
				"auth: using an in-process token store — rotation and revocation do not carry across instances; "+
					"use the redis driver when running more than one")
		}
	}
	return nil
}

// Health checks connectivity to the standalone Redis store owned by this
// Pillar. Shared Redis clients (injected via WithSharedRedis / WithRedisClient)
// are probed by their owning Pillar; stateless and memory stores are always
// healthy.
func (j *JWT) Health(ctx context.Context) error {
	if j.ownedClient == nil {
		return nil
	}
	return j.ownedClient.Ping(ctx).Err()
}

// Stop closes the Redis client this Pillar dialled for itself. A client
// injected with WithRedisClient is left alone — its owner closes it. Safe
// to call more than once.
func (j *JWT) Stop(_ context.Context) error {
	client := j.ownedClient
	if client == nil {
		return nil
	}
	j.ownedClient = nil
	return client.Close()
}

func isMemoryStore(s Store) bool {
	_, ok := s.(*MemoryStore)
	return ok
}
