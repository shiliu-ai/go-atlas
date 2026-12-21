package atlas

import (
	"fmt"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/spf13/viper"
)

// Core is the limited view of Atlas exposed to Pillars during Init.
// It provides access to configuration, logging, and previously-initialized
// Pillars without exposing the full Atlas instance.
type Core struct {
	serviceName  string
	config       *viper.Viper
	envPrefix    string
	strictConfig bool
	logger       log.Logger
	registry     *pillarRegistry
}

// newCore creates a Core from a viper config, env prefix, logger, and registry.
// This is intended for internal use by Atlas.
func newCore(serviceName string, config *viper.Viper, envPrefix string, strictConfig bool, logger log.Logger, registry *pillarRegistry) *Core {
	return &Core{
		serviceName:  serviceName,
		config:       config,
		envPrefix:    envPrefix,
		strictConfig: strictConfig,
		logger:       logger,
		registry:     registry,
	}
}

// ServiceName returns the service name passed to atlas.New.
// Pillars use this as the single source of truth for identifiers like
// OTel's service.name Resource attribute.
func (c *Core) ServiceName() string { return c.serviceName }

// Unmarshal deserializes the config section at key into target.
func (c *Core) Unmarshal(key string, target any) error {
	return unmarshalSection(c.config, c.envPrefix, key, target, c.logger, c.strictConfig)
}

// Logger returns a sub-logger with the given name prefix.
func (c *Core) Logger(name string) log.Logger {
	return c.logger.WithFields(log.F("pillar", name))
}

// TryResolve retrieves an already-initialized Pillar matching T (concrete type
// or interface) during Pillar.Init. Only Pillars registered earlier in
// atlas.New that have completed Init are returned, preventing use-before-init.
func TryResolve[T Pillar](c *Core) (T, bool) {
	if c == nil {
		var zero T
		return zero, false
	}
	return tryResolvePillar[T](c.registry)
}

// Resolve retrieves an already-initialized Pillar matching T during Pillar.Init,
// panicking if no matching initialized Pillar is found.
func Resolve[T Pillar](c *Core) T {
	p, ok := TryResolve[T](c)
	if !ok {
		var zero T
		panic(fmt.Sprintf("atlas: pillar %T not initialized before dependency", zero))
	}
	return p
}
