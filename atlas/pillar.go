package atlas

import (
	"context"
	"fmt"

	"github.com/gin-gonic/gin"
)

// Pillar is the unified protocol for all infrastructure components.
// Every module (database, cache, SMS, storage, etc.) implements this interface
// to participate in the Atlas lifecycle.
type Pillar interface {
	Name() string
	Init(core *Core) error
	Stop(ctx context.Context) error
}

// Starter is implemented by Pillars that need background goroutines.
type Starter interface {
	Start(ctx context.Context) error
}

// HealthChecker is implemented by Pillars that support health checks.
type HealthChecker interface {
	Health(ctx context.Context) error
}

// MiddlewareProvider is implemented by Pillars that inject global middleware.
type MiddlewareProvider interface {
	Middleware() []gin.HandlerFunc
}

// PreMiddlewareProvider is an optional interface for Pillars whose middleware
// must wrap the core request pipeline (after Recovery, before RequestID,
// Logging, CORS, and RateLimit) — for example OpenTelemetry HTTP tracing and
// metrics. If a Pillar implements both PreMiddlewareProvider and
// MiddlewareProvider, Atlas mounts PreMiddleware() in the early slot and does
// not mount Middleware() a second time.
type PreMiddlewareProvider interface {
	PreMiddleware() []gin.HandlerFunc
}

// RouteProvider is implemented by Pillars that need to mount HTTP routes on
// the service base group (for example the telemetry pillar exposing
// /metrics). Called once after middleware is wired and before Run.
type RouteProvider interface {
	Routes(group *gin.RouterGroup)
}

// RateLimiterProvider is an optional interface implemented by a Pillar that
// supplies the global HTTP RateLimiter (for example pillar/ratelimit). When
// atlas.WithRateLimiter is not explicitly provided, Atlas uses the first
// Pillar implementing RateLimiterProvider instead of the local in-memory store.
type RateLimiterProvider interface {
	RateLimiter() RateLimiter
}

// pillarRegistry holds registered Pillar instances and tracks their order.
type pillarRegistry struct {
	pillars     map[string]Pillar
	pillarOrder []string
	initialized map[string]bool
}

// newPillarRegistry creates an empty pillarRegistry.
func newPillarRegistry() *pillarRegistry {
	return &pillarRegistry{
		pillars:     make(map[string]Pillar),
		pillarOrder: []string{},
		initialized: make(map[string]bool),
	}
}

// markInitialized records that the named Pillar has completed Init and may be
// resolved by subsequent Pillars via TryResolve.
func (r *pillarRegistry) markInitialized(name string) {
	if r.initialized == nil {
		r.initialized = make(map[string]bool)
	}
	r.initialized[name] = true
}

// Register adds a Pillar and tracks registration order.
// Panics if a Pillar with the same Name() is already registered.
func (r *pillarRegistry) Register(p Pillar) {
	name := p.Name()
	if _, exists := r.pillars[name]; exists {
		panic(fmt.Sprintf("atlas: duplicate pillar name %q", name))
	}
	r.pillars[name] = p
	r.pillarOrder = append(r.pillarOrder, name)
}

// Pillars returns the registered pillars in registration order.
func (r *pillarRegistry) Pillars() []Pillar {
	result := make([]Pillar, 0, len(r.pillarOrder))
	for _, name := range r.pillarOrder {
		result = append(result, r.pillars[name])
	}
	return result
}

// usePillar retrieves a registered Pillar by concrete type.
// Panics if no Pillar of the given type is found.
func usePillar[T Pillar](r *pillarRegistry) T {
	for _, p := range r.pillars {
		if t, ok := p.(T); ok {
			return t
		}
	}
	var zero T
	panic(fmt.Sprintf("atlas: pillar %T not registered", zero))
}

// tryUsePillar retrieves a registered Pillar by concrete type without panicking.
// Returns the pillar and true if found, zero value and false otherwise.
func tryUsePillar[T Pillar](r *pillarRegistry) (T, bool) {
	for _, name := range r.pillarOrder {
		if t, ok := r.pillars[name].(T); ok {
			return t, true
		}
	}
	var zero T
	return zero, false
}

// tryResolvePillar retrieves an already-initialized Pillar matching T (concrete
// type or interface) in deterministic registration order.
func tryResolvePillar[T Pillar](r *pillarRegistry) (T, bool) {
	if r == nil {
		var zero T
		return zero, false
	}
	for _, name := range r.pillarOrder {
		if !r.initialized[name] {
			continue
		}
		if t, ok := r.pillars[name].(T); ok {
			return t, true
		}
	}
	var zero T
	return zero, false
}
