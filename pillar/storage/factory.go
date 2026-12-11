package storage

import (
	"context"
	"fmt"

	"github.com/shiliu-ai/go-atlas/internal/lazy"
)

const DefaultName = "default"

// Config is the unified storage configuration.
type Config struct {
	Driver string    `mapstructure:"driver"` // "s3", "cos", "oss", "tos"
	S3     S3Config  `mapstructure:"s3"`
	COS    COSConfig `mapstructure:"cos"`
	OSS    OSSConfig `mapstructure:"oss"`
	TOS    TOSConfig `mapstructure:"tos"`
}

// newStorage creates a Storage instance based on the driver specified in Config.
func newStorage(ctx context.Context, cfg Config) (Storage, error) {
	switch cfg.Driver {
	case "s3":
		return NewS3(ctx, cfg.S3)
	case "cos":
		return NewCOS(cfg.COS)
	case "oss":
		return NewOSS(cfg.OSS)
	case "tos":
		return NewTOS(cfg.TOS)
	default:
		return nil, fmt.Errorf("storage: unsupported driver %q", cfg.Driver)
	}
}

// Manager manages multiple named storage instances with lazy initialization.
type Manager struct {
	reg *lazy.Registry[Config, Storage]
}

// Get returns the named storage instance, initializing it on first access.
func (m *Manager) Get(name string) (Storage, error) {
	return m.reg.Get(name)
}

// MustGet returns the named storage instance or panics on error.
func (m *Manager) MustGet(name string) Storage {
	return m.reg.MustGet(name)
}

// Default returns the "default" storage instance.
func (m *Manager) Default() (Storage, error) {
	return m.Get(DefaultName)
}

// Config returns the raw configuration for the named storage. Useful when
// application code needs metadata (bucket, region, ...) without going through
// the Storage interface.
func (m *Manager) Config(name string) (Config, bool) {
	return m.reg.Config(name)
}

// Names returns all configured storage names.
func (m *Manager) Names() []string {
	return m.reg.Names()
}
