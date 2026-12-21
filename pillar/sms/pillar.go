package sms

import (
	"context"
	"fmt"

	"github.com/shiliu-ai/go-atlas/atlas"
)

// Manager manages multiple named SMS instances with lazy initialization.
type Manager struct {
	reg *atlas.LazyRegistry[Config, SMS]
}

// Get returns the named SMS instance, initializing it on first access.
func (m *Manager) Get(name string) (SMS, error) {
	return m.reg.Get(name)
}

// MustGet returns the named SMS instance or panics on error.
func (m *Manager) MustGet(name string) SMS {
	return m.reg.MustGet(name)
}

// Default returns the "default" SMS instance.
func (m *Manager) Default() (SMS, error) {
	return m.Get(DefaultName)
}

// Names returns all configured SMS instance names.
func (m *Manager) Names() []string {
	return m.reg.Names()
}

// Pillar returns an atlas.Option that registers the SMS Pillar.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		mgr := &Manager{}
		for _, opt := range opts {
			opt(mgr)
		}
		a.Register(mgr)
	}
}

// Of retrieves the SMS Manager from an Atlas instance.
func Of(a *atlas.Atlas) *Manager {
	return atlas.Use[*Manager](a)
}

// Option configures the SMS Pillar.
type Option func(*Manager)

// Ensure interface compliance.
var _ atlas.Pillar = (*Manager)(nil)
var _ atlas.HealthChecker = (*Manager)(nil)

func (m *Manager) Name() string { return "sms" }

func (m *Manager) Init(core *atlas.Core) error {
	var cfg map[string]Config
	if err := core.Unmarshal("sms", &cfg); err != nil {
		return fmt.Errorf("sms: %w", err)
	}
	m.reg = atlas.NewLazyRegistry("sms", cfg, func(name string, c Config) (SMS, error) {
		svc, err := newSMS(c)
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

// Health probes all initialized SMS instances, matching database.Manager's
// behavior (so services that only configure named instances without "default"
// are not falsely reported unhealthy).
func (m *Manager) Health(ctx context.Context) error {
	for name, svc := range m.reg.Snapshot() {
		if err := svc.Ping(ctx); err != nil {
			return fmt.Errorf("sms: health %q: %w", name, err)
		}
	}
	return nil
}
