package database

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/atlas"
)

const (
	DefaultName          = "default"
	defaultSlowThreshold = 200 * time.Millisecond
	defaultPingTimeout   = 5 * time.Second
)

// Config holds database configuration.
type Config struct {
	Driver        string        `mapstructure:"driver"` // mysql, postgres
	DSN           string        `mapstructure:"dsn"`
	MaxOpenConns  int           `mapstructure:"max_open_conns"`
	MaxIdleConns  int           `mapstructure:"max_idle_conns"`
	MaxLifetime   time.Duration `mapstructure:"max_lifetime"`
	MaxIdleTime   time.Duration `mapstructure:"max_idle_time"`
	PingTimeout   time.Duration `mapstructure:"ping_timeout"`
	SlowThreshold time.Duration `mapstructure:"slow_threshold"`
	EagerInit     bool          `mapstructure:"eager_init"`
	ShowSQL       bool          `mapstructure:"show_sql"`
	LogLevel      string        `mapstructure:"log_level"`
	// IgnoreRecordNotFoundError controls whether gorm.ErrRecordNotFound is logged
	// at ERROR. It is a *bool so an absent config key (nil) defaults to true —
	// record-not-found is normal First()+errors.Is control flow, not an error.
	// Set it to false explicitly to restore GORM's default of logging it.
	IgnoreRecordNotFoundError *bool `mapstructure:"ignore_record_not_found_error"`
}

// Manager manages multiple named database connections with lazy initialization
// (or eager fail-fast initialization when Config.EagerInit is true).
type Manager struct {
	reg    *atlas.LazyRegistry[Config, *gorm.DB]
	logger log.Logger

	metricMu  sync.Mutex
	metricReg metric.Registration
}

// Get returns the named database connection, initializing it on first access.
func (m *Manager) Get(name string) (*gorm.DB, error) {
	return m.reg.Get(name)
}

// MustGet returns the named database connection or panics.
func (m *Manager) MustGet(name string) *gorm.DB {
	return m.reg.MustGet(name)
}

// Default returns the "default" database connection.
func (m *Manager) Default() (*gorm.DB, error) {
	return m.Get(DefaultName)
}

// Names returns all configured connection names.
func (m *Manager) Names() []string {
	return m.reg.Names()
}

// resolveLogLevel maps Atlas string log levels and the ShowSQL override onto
// GORM's logger.LogLevel enum (Silent=1 < Error=2 < Warn=3 < Info=4).
func resolveLogLevel(logLevel string, showSQL bool) logger.LogLevel {
	lvl := logger.Silent
	switch logLevel {
	case "debug", "info":
		lvl = logger.Info
	case "warn":
		lvl = logger.Warn
	case "error":
		lvl = logger.Error
	}
	if showSQL && lvl < logger.Info {
		lvl = logger.Info
	}
	return lvl
}

// openDB creates a new gorm.DB from config.
func openDB(name string, cfg Config, l log.Logger) (*gorm.DB, error) {
	var dialector gorm.Dialector
	switch cfg.Driver {
	case "mysql":
		dialector = mysql.Open(cfg.DSN)
	case "postgres":
		dialector = postgres.Open(cfg.DSN)
	default:
		return nil, fmt.Errorf("database: unsupported driver %q", cfg.Driver)
	}

	gormCfg := &gorm.Config{}

	lvl := resolveLogLevel(cfg.LogLevel, cfg.ShowSQL)
	if l == nil {
		l = log.Global()
	}
	// Default to ignoring ErrRecordNotFound (nil == unset). record-not-found is
	// normal control flow (First()+errors.Is), not a real error, and logging it
	// at ERROR floods the error stream. Opt out by setting the key to false.
	ignoreNotFound := true
	if cfg.IgnoreRecordNotFoundError != nil {
		ignoreNotFound = *cfg.IgnoreRecordNotFoundError
	}
	slowThreshold := cfg.SlowThreshold
	if slowThreshold <= 0 {
		slowThreshold = defaultSlowThreshold
	}
	gormCfg.Logger = newGormLogger(l, lvl, slowThreshold, ignoreNotFound)

	db, err := gorm.Open(dialector, gormCfg)
	if err != nil {
		return nil, fmt.Errorf("database: open: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("database: get sql.DB: %w", err)
	}

	if cfg.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.MaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(cfg.MaxLifetime)
	}
	if cfg.MaxIdleTime > 0 {
		sqlDB.SetConnMaxIdleTime(cfg.MaxIdleTime)
	}

	pingTimeout := cfg.PingTimeout
	if pingTimeout <= 0 {
		pingTimeout = defaultPingTimeout
	}
	pingCtx, pingCancel := context.WithTimeout(context.Background(), pingTimeout)
	err = sqlDB.PingContext(pingCtx)
	pingCancel()
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("database: ping: %w", err)
	}

	if err := db.Use(newOtelPlugin(cfg.Driver, name, ignoreNotFound)); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("database: install otel plugin: %w", err)
	}

	return db, nil
}

// registerPoolMetrics registers a single set of OTel observable instruments
// and one callback for this Manager, reporting sql.DB pool stats for every
// initialized connection. Must be called while holding m.mu (or before use).
func (m *Manager) registerPoolMetrics() metric.Registration {
	meter := otel.Meter("github.com/shiliu-ai/go-atlas/pillar/database")
	usage, err := meter.Int64ObservableUpDownCounter(
		"db.client.connections.usage",
		metric.WithDescription("Number of connections currently in use or idle"),
	)
	if err != nil {
		return nil
	}
	maxOpen, err := meter.Int64ObservableGauge(
		"db.client.connections.max",
		metric.WithDescription("Maximum number of open connections to the database"),
	)
	if err != nil {
		return nil
	}
	waitCount, err := meter.Int64ObservableCounter(
		"db.client.connections.wait_count",
		metric.WithDescription("Total number of connections waited for"),
	)
	if err != nil {
		return nil
	}

	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for name, db := range m.reg.Snapshot() {
			sqlDB, err := db.DB()
			if err != nil {
				continue
			}
			stats := sqlDB.Stats()
			poolAttr := attribute.String("db.pool.name", name)
			o.ObserveInt64(usage, int64(stats.InUse), metric.WithAttributes(poolAttr, attribute.String("state", "used")))
			o.ObserveInt64(usage, int64(stats.Idle), metric.WithAttributes(poolAttr, attribute.String("state", "idle")))
			o.ObserveInt64(maxOpen, int64(stats.MaxOpenConnections), metric.WithAttributes(poolAttr))
			o.ObserveInt64(waitCount, stats.WaitCount, metric.WithAttributes(poolAttr))
		}
		return nil
	}, usage, maxOpen, waitCount)
	if err != nil {
		return nil
	}
	return reg
}
