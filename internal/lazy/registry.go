// Package lazy provides a concurrency-safe, double-checked lazy registry for
// named infrastructure instances (databases, object storage, email, SMS).
package lazy

import (
	"fmt"
	"maps"
	"slices"
	"sync"
)

// Registry manages named configurations and lazily initializes instances on
// first Get, caching them for subsequent calls.
type Registry[C any, T any] struct {
	kind    string
	configs map[string]C
	initFn  func(name string, cfg C) (T, error)

	mu        sync.RWMutex
	instances map[string]T
}

// New creates a Registry for the given resource kind (used in error messages),
// config map, and constructor function.
func New[C any, T any](kind string, configs map[string]C, initFn func(name string, cfg C) (T, error)) *Registry[C, T] {
	return &Registry[C, T]{
		kind:      kind,
		configs:   configs,
		initFn:    initFn,
		instances: make(map[string]T, len(configs)),
	}
}

// Get returns the named instance, initializing it once on first access.
func (r *Registry[C, T]) Get(name string) (T, error) {
	if r == nil {
		var zero T
		return zero, fmt.Errorf("lazy: registry not initialized")
	}

	// Fast path: already initialized.
	r.mu.RLock()
	if inst, ok := r.instances[name]; ok {
		r.mu.RUnlock()
		return inst, nil
	}
	r.mu.RUnlock()

	// Slow path: initialize under write lock.
	r.mu.Lock()
	defer r.mu.Unlock()

	if inst, ok := r.instances[name]; ok {
		return inst, nil
	}

	cfg, ok := r.configs[name]
	if !ok {
		var zero T
		return zero, fmt.Errorf("%s: unknown instance %q", r.kind, name)
	}

	if r.initFn == nil {
		var zero T
		return zero, fmt.Errorf("%s: registry has nil init function", r.kind)
	}

	inst, err := r.initFn(name, cfg)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("%s: init %q: %w", r.kind, name, err)
	}

	r.instances[name] = inst
	return inst, nil
}

// MustGet returns the named instance or panics on error.
func (r *Registry[C, T]) MustGet(name string) T {
	inst, err := r.Get(name)
	if err != nil {
		panic(err)
	}
	return inst
}

// Config returns the raw configuration for name.
func (r *Registry[C, T]) Config(name string) (C, bool) {
	if r == nil {
		var zero C
		return zero, false
	}
	cfg, ok := r.configs[name]
	return cfg, ok
}

// Names returns all configured instance names in sorted order.
func (r *Registry[C, T]) Names() []string {
	if r == nil {
		return nil
	}
	names := make([]string, 0, len(r.configs))
	for name := range r.configs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Snapshot returns a shallow copy of currently initialized instances so callers
// (such as Health checks or metrics callbacks) can iterate without holding the
// registry lock across network I/O.
func (r *Registry[C, T]) Snapshot() map[string]T {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.instances) == 0 {
		return nil
	}
	out := make(map[string]T, len(r.instances))
	maps.Copy(out, r.instances)
	return out
}

// Reset atomically swaps out and returns all initialized instances, leaving
// the registry empty. Intended for Stop/shutdown cleanup.
func (r *Registry[C, T]) Reset() map[string]T {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.instances
	r.instances = make(map[string]T)
	return prev
}
