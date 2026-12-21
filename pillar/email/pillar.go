package email

import (
	"context"
	"fmt"

	"github.com/shiliu-ai/go-atlas/atlas"
)

// Manager manages multiple named Email instances with lazy initialization.
type Manager struct {
	reg *atlas.LazyRegistry[Config, Email]
}

// Get returns the named Email instance, initializing it on first access.
func (m *Manager) Get(name string) (Email, error) {
	return m.reg.Get(name)
}

// MustGet returns the named Email instance or panics on error.
func (m *Manager) MustGet(name string) Email {
	return m.reg.MustGet(name)
}

// Default returns the "default" Email instance.
func (m *Manager) Default() (Email, error) {
	return m.Get(DefaultName)
}

// Names returns all configured Email instance names.
func (m *Manager) Names() []string {
	return m.reg.Names()
}

// Pillar returns an atlas.Option that registers the Email Pillar.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		mgr := &Manager{}
		for _, opt := range opts {
			opt(mgr)
		}
		a.Register(mgr)
	}
}

// Of retrieves the Email Manager from an Atlas instance.
func Of(a *atlas.Atlas) *Manager {
	return atlas.Use[*Manager](a)
}

// Option configures the Email Pillar.
type Option func(*Manager)

// Ensure interface compliance at compile time.
var _ atlas.Pillar = (*Manager)(nil)
var _ atlas.HealthChecker = (*Manager)(nil)

func (m *Manager) Name() string { return "email" }

func (m *Manager) Init(core *atlas.Core) error {
	var cfg map[string]Config
	if err := core.Unmarshal("email", &cfg); err != nil {
		return fmt.Errorf("email: %w", err)
	}
	m.reg = atlas.NewLazyRegistry("email", cfg, func(name string, c Config) (Email, error) {
		svc, err := newEmail(c)
		if err != nil {
			return nil, err
		}
		return wrapTracing(name, c.Driver, svc), nil
	})
	return nil
}

func (m *Manager) Stop(_ context.Context) error {
	m.reg.Reset()
	return nil
}

// Health probes all initialized Email instances, matching database.Manager's
// behavior (so services that only configure named instances without "default"
// are not falsely reported unhealthy).
func (m *Manager) Health(ctx context.Context) error {
	for name, svc := range m.reg.Snapshot() {
		if err := svc.Ping(ctx); err != nil {
			return fmt.Errorf("email: health %q: %w", name, err)
		}
	}
	return nil
}
