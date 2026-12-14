package database

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/shiliu-ai/go-atlas/atlas"
	"github.com/shiliu-ai/go-atlas/internal/lazy"
)

// Pillar returns an atlas.Option that registers the database Pillar.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		m := &Manager{}
		for _, opt := range opts {
			opt(m)
		}
		a.Register(m)
	}
}

// Of retrieves the database Manager from an Atlas instance.
func Of(a *atlas.Atlas) *Manager {
	return atlas.Use[*Manager](a)
}

// Option configures the database Pillar.
type Option func(*Manager)

// Ensure interface compliance.
var _ atlas.Pillar = (*Manager)(nil)
var _ atlas.HealthChecker = (*Manager)(nil)

func (m *Manager) Name() string { return "databases" }

func (m *Manager) Init(core *atlas.Core) error {
	var cfg map[string]Config
	if err := core.Unmarshal("databases", &cfg); err != nil {
		return fmt.Errorf("databases: %w", err)
	}
	m.logger = core.Logger("database")
	m.reg = lazy.New("database", cfg, func(name string, c Config) (*gorm.DB, error) {
		db, err := openDB(name, c, m.logger)
		if err != nil {
			return nil, err
		}
		m.ensurePoolMetrics()
		return db, nil
	})

	for name, c := range cfg {
		if c.EagerInit {
			if _, err := m.Get(name); err != nil {
				_ = m.Stop(context.Background())
				return err
			}
		}
	}
	return nil
}

func (m *Manager) ensurePoolMetrics() {
	m.metricMu.Lock()
	defer m.metricMu.Unlock()
	if m.metricReg == nil {
		m.metricReg = m.registerPoolMetrics()
	}
}

func (m *Manager) Stop(ctx context.Context) error {
	m.metricMu.Lock()
	if m.metricReg != nil {
		_ = m.metricReg.Unregister()
		m.metricReg = nil
	}
	m.metricMu.Unlock()

	var firstErr error
	for name, db := range m.reg.Reset() {
		sqlDB, err := db.DB()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("database: close %q: %w", name, err)
			}
			continue
		}
		if err := sqlDB.Close(); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("database: close %q: %w", name, err)
			}
		}
	}
	return firstErr
}

func (m *Manager) Health(ctx context.Context) error {
	for name, db := range m.reg.Snapshot() {
		sqlDB, err := db.DB()
		if err != nil {
			return fmt.Errorf("database: health %q: %w", name, err)
		}
		if err := sqlDB.PingContext(ctx); err != nil {
			return fmt.Errorf("database: health %q: %w", name, err)
		}
	}
	return nil
}
