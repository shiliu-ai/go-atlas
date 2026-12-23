package atlas

import (
	"fmt"
	"maps"
	"slices"
	"sync"
)

type lazyCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// LazyRegistry is a concurrency-safe lazy registry for named infrastructure
// instances (databases, object storage, email, SMS, or custom external
// Pillars). It manages named configurations and initializes each instance at
// most once on first Get, caching it for subsequent calls.
//
// Initialization is coordinated per key so slow or failing initialization of
// one named instance never blocks fast-path reads, health snapshots, or
// initialization of other independent instances.
type LazyRegistry[C any, T any] struct {
	kind    string
	configs map[string]C
	initFn  func(name string, cfg C) (T, error)

	mu        sync.RWMutex
	gen       uint64
	instances map[string]T
	inflight  map[string]*lazyCall[T]
}

// NewLazyRegistry creates a LazyRegistry for the given resource kind (used in
// error messages), config map, and constructor function.
func NewLazyRegistry[C any, T any](kind string, configs map[string]C, initFn func(name string, cfg C) (T, error)) *LazyRegistry[C, T] {
	return &LazyRegistry[C, T]{
		kind:      kind,
		configs:   maps.Clone(configs),
		initFn:    initFn,
		instances: make(map[string]T, len(configs)),
		inflight:  make(map[string]*lazyCall[T]),
	}
}

// Get returns the named instance, initializing it once on first access.
func (r *LazyRegistry[C, T]) Get(name string) (T, error) {
	if r == nil {
		var zero T
		return zero, fmt.Errorf("atlas: lazy registry not initialized")
	}

	// Fast path: already initialized.
	r.mu.RLock()
	if inst, ok := r.instances[name]; ok {
		r.mu.RUnlock()
		return inst, nil
	}
	r.mu.RUnlock()

	// Coordinate per-key initialization without holding r.mu across initFn.
	r.mu.Lock()
	if inst, ok := r.instances[name]; ok {
		r.mu.Unlock()
		return inst, nil
	}
	if call, ok := r.inflight[name]; ok {
		r.mu.Unlock()
		<-call.done
		return call.val, call.err
	}

	cfg, ok := r.configs[name]
	if !ok {
		r.mu.Unlock()
		var zero T
		return zero, fmt.Errorf("%s: unknown instance %q", r.kind, name)
	}
	if r.initFn == nil {
		r.mu.Unlock()
		var zero T
		return zero, fmt.Errorf("%s: registry has nil init function", r.kind)
	}

	call := &lazyCall[T]{done: make(chan struct{})}
	r.inflight[name] = call
	gen := r.gen
	r.mu.Unlock()

	// Ensure waiters are always unblocked and inflight is cleaned up even if
	// initFn panics.
	completed := false
	defer func() {
		if !completed {
			r.mu.Lock()
			if r.inflight[name] == call {
				delete(r.inflight, name)
			}
			r.mu.Unlock()
			close(call.done)
		}
	}()

	inst, err := r.initFn(name, cfg)
	if err != nil {
		err = fmt.Errorf("%s: init %q: %w", r.kind, name, err)
	}

	r.mu.Lock()
	if err == nil && r.gen == gen {
		r.instances[name] = inst
	}
	if r.inflight[name] == call {
		delete(r.inflight, name)
	}
	call.val, call.err = inst, err
	completed = true
	r.mu.Unlock()
	close(call.done)

	return inst, err
}

// MustGet returns the named instance or panics on error.
func (r *LazyRegistry[C, T]) MustGet(name string) T {
	inst, err := r.Get(name)
	if err != nil {
		panic(err)
	}
	return inst
}

// Config returns the raw configuration for name.
func (r *LazyRegistry[C, T]) Config(name string) (C, bool) {
	if r == nil {
		var zero C
		return zero, false
	}
	cfg, ok := r.configs[name]
	return cfg, ok
}

// Names returns all configured instance names in sorted order.
func (r *LazyRegistry[C, T]) Names() []string {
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
func (r *LazyRegistry[C, T]) Snapshot() map[string]T {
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
func (r *LazyRegistry[C, T]) Reset() map[string]T {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	prev := r.instances
	r.instances = make(map[string]T)
	return prev
}
