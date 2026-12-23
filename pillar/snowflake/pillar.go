package snowflake

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/artifact/id"
	"github.com/shiliu-ai/go-atlas/atlas"
)

// Pillar returns an atlas.Option that registers the snowflake Pillar.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		m := &Manager{}
		for _, opt := range opts {
			opt(m)
		}
		a.Register(m)
	}
}

// Of retrieves the snowflake Manager from an Atlas instance.
func Of(a *atlas.Atlas) *Manager { return atlas.Use[*Manager](a) }

// Option configures the snowflake Pillar.
type Option func(*Manager)

// WithAllocator injects a custom worker-ID Allocator, replacing the default
// config-driven Redis allocation. Use it to back allocation with a different
// coordinator (etcd, Consul, a database, ...) or a fake in tests. When set, a
// Redis address or static worker_id is not required in config.
func WithAllocator(a Allocator) Option {
	return func(m *Manager) { m.allocator = a }
}

// WithRedisClient makes the default Redis allocator reuse an existing client
// (e.g. the cache pillar's) instead of dialing its own, sharing the connection
// pool. The injected client is not closed on Stop — its owner keeps that
// responsibility. Ignored when WithAllocator is set.
func WithRedisClient(client *redis.Client) Option {
	return func(m *Manager) { m.injectedClient = client }
}

// redisClientProvider is satisfied structurally by *cache.RedisCache (and any
// custom Redis Pillar exposing Client()), allowing snowflake to reuse an
// already initialized Redis pool without importing pillar/cache.
type redisClientProvider interface {
	atlas.Pillar
	Client() *redis.Client
}

// WithSharedRedis makes the default Redis allocator reuse the Redis client from
// an already initialized Redis Pillar (such as cache.Pillar()), sharing its
// connection pool instead of dialing its own. The Redis Pillar must be
// registered before snowflake.Pillar() in atlas.New(); otherwise Init returns
// an error. Ignored when WithAllocator or WithRedisClient is set.
func WithSharedRedis() Option {
	return func(m *Manager) { m.sharedRedis = true }
}

var (
	_ atlas.Pillar        = (*Manager)(nil)
	_ atlas.Starter       = (*Manager)(nil)
	_ atlas.HealthChecker = (*Manager)(nil)
)

func (m *Manager) Name() string { return "snowflake" }

func (m *Manager) Init(core *atlas.Core) error {
	var cfg Config
	if err := core.Unmarshal("snowflake", &cfg); err != nil {
		// When an allocator or shared Redis client is supplied in code, an absent
		// snowflake YAML section is fine (timings have sane defaults), but a
		// genuine decode/type error in a present section must still fail fast.
		if !errors.Is(err, atlas.ErrConfigNotFound) || (m.allocator == nil && m.injectedClient == nil && !m.sharedRedis) {
			return fmt.Errorf("snowflake: %w", err)
		}
	}

	if m.allocator == nil && m.injectedClient == nil && m.sharedRedis {
		provider, ok := atlas.TryResolve[redisClientProvider](core)
		if !ok || provider.Client() == nil {
			return fmt.Errorf("snowflake: WithSharedRedis requires a Redis pillar (e.g. cache.Pillar()) registered before snowflake.Pillar()")
		}
		m.injectedClient = provider.Client()
	}

	cfg = cfg.withDefaults()
	if err := cfg.validate(m.allocator != nil || m.injectedClient != nil); err != nil {
		return err
	}

	m.logger = core.Logger("snowflake")
	if m.logger == nil {
		m.logger = log.Global()
	}
	m.failSafe = cfg.FailMode != "besteffort"
	m.ttl, m.renew, m.safety = cfg.TTL, cfg.RenewInterval, cfg.SafetyMargin

	// An injected allocator (WithAllocator) wins; it is treated as lease-based so
	// the renewer/watchdog run (a static-style allocator's Renew is a harmless
	// no-op). Otherwise build from config: static worker_id or a Redis allocator
	// that reuses an injected client (WithRedisClient) or dials its own.
	builtAllocator := false
	switch {
	case m.allocator != nil:
		// use as-is
	case cfg.WorkerID != nil:
		m.static = true
		m.allocator = &staticAllocator{workerID: *cfg.WorkerID}
	default:
		alloc, err := newRedisAllocator(cfg, m.injectedClient)
		if err != nil {
			return err
		}
		m.allocator = alloc
		builtAllocator = true
	}

	cleanupAllocator := func(acquired bool) {
		if !builtAllocator {
			return
		}
		if acquired {
			relCtx, relCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = m.allocator.Release(relCtx)
			relCancel()
		}
		_ = m.allocator.Close()
		m.allocator = nil
	}

	acquireTimeout := min(cfg.TTL, 10*time.Second)
	acqCtx, acqCancel := context.WithTimeout(context.Background(), acquireTimeout)
	t0 := time.Now()
	wid, err := m.allocator.Acquire(acqCtx)
	acqCancel()
	if err != nil {
		cleanupAllocator(false)
		return fmt.Errorf("snowflake: %w", err)
	}
	sf, err := id.NewSnowflake(wid)
	if err != nil {
		cleanupAllocator(true)
		return fmt.Errorf("snowflake: %w", err)
	}
	m.gen = &Generator{}
	m.gen.setSnowflake(sf)
	// Anchor the lease estimate to before Acquire so it is never longer than the
	// real Redis TTL (see Manager.tryRenew).
	newLease := t0.Add(cfg.TTL)
	m.setLease(newLease)
	m.openGateIfSafe(newLease)

	mode := "static"
	if !m.static {
		mode = "redis"
	}
	m.logger.Info(context.Background(), "snowflake worker id acquired",
		log.F("worker_id", wid), log.F("mode", mode))
	return nil
}

// Start launches lease renewal for the Redis allocator. Static allocation has
// nothing to renew. Safe against concurrent Stop calls.
func (m *Manager) Start(ctx context.Context) error {
	if m.static {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.lifecycleMu.Lock()
	if m.stopped || ctx.Err() != nil {
		m.lifecycleMu.Unlock()
		return nil
	}
	loopCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(2)
	m.lifecycleMu.Unlock()

	// renewer: extend the lease on schedule (bounded), re-acquire if lost.
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(m.renew)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				m.tryRenew(loopCtx)
			}
		}
	}()

	// watchdog: close the gate on wall-clock before the lease expires, even if
	// a renewal is blocked. Runs at a fraction of the safety margin.
	watchEvery := m.safety / 2
	if watchEvery <= 0 {
		watchEvery = time.Second
	}
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(watchEvery)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				m.checkLease(time.Now())
			}
		}
	}()
	return nil
}

// Stop stops renewal and releases the worker ID. Safe to call concurrently with
// Start or more than once.
func (m *Manager) Stop(ctx context.Context) error {
	m.lifecycleMu.Lock()
	m.stopped = true
	cancel := m.cancel
	m.cancel = nil
	m.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait() // ensure no renewal is in flight before releasing
	if m.allocator == nil {
		return nil
	}
	relErr := m.allocator.Release(ctx)
	closeErr := m.allocator.Close()
	if relErr != nil {
		return relErr
	}
	return closeErr
}

// Health reports unhealthy when the fail-safe gate is closed (lease lost),
// surfacing on /healthz (503) for monitoring. By design this does NOT drain
// /readyz: a shared-Redis blip loses every replica's lease at once, so draining
// all replicas together would be the exact cascade the readiness split avoids.
// Duplicate IDs are prevented by the gate itself (Generate returns
// ErrUnavailable), not by draining traffic.
func (m *Manager) Health(_ context.Context) error {
	if m.gen == nil || !m.gen.open.Load() {
		return fmt.Errorf("snowflake: generation unavailable (worker id lease lost)")
	}
	return nil
}
