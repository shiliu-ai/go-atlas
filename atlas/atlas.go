package atlas

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"

	"github.com/shiliu-ai/go-atlas/aether/i18n"
	"github.com/shiliu-ai/go-atlas/aether/log"

	"golang.org/x/text/language"
)

// Atlas is the central framework instance that manages configuration,
// HTTP server, Pillars, middleware, and lifecycle.
type Atlas struct {
	name         string
	configName   string
	configPaths  []string
	envPrefix    string
	strictConfig bool

	config  *viper.Viper
	coreCfg coreConfig
	logger  log.Logger
	srv     *server

	registry *pillarRegistry

	extraMiddleware []gin.HandlerFunc
	skipDefaultMW   bool
	i18nBundle      *i18n.Bundle

	// rateLimitStore holds a reference to the rate limiter store (if any)
	// so its cleanup goroutine can be stopped during shutdown.
	rateLimitStore *memStore

	// readiness holds the lifecycle readiness state served by /readyz
	// (see readiness.go). Zero value is readinessStarting.
	readiness atomic.Int32

	// rateLimiter, if set via WithRateLimiter, replaces the default local
	// rate limiter (e.g. a distributed Redis limiter from pillar/ratelimit).
	rateLimiter RateLimiter

	// Lightweight lifecycle hooks registered via OnStart/OnStop or WithOnStart/WithOnStop.
	onStart []func(context.Context) error
	onStop  []func(context.Context) error
}

// New creates and initializes an Atlas instance, panicking on initialization error.
// Use NewE when you prefer explicit error handling (e.g. in tests or custom boot code).
func New(name string, opts ...Option) *Atlas {
	a, err := NewE(name, opts...)
	if err != nil {
		panic(err.Error())
	}
	return a
}

// NewE creates and initializes an Atlas instance, returning an error instead of
// panicking if configuration, server setup, Pillar Init, or middleware validation fails.
//
// Initialization flow:
//  1. Create Atlas with defaults
//  2. Apply all Options (registers Pillars and settings)
//  3. Load config (Viper)
//  4. Init Core (logger, i18n, server)
//  5. Init Pillars (in registration order; unwinds earlier Pillars on failure)
//  6. Setup middleware (Recovery -> PreMiddleware -> core -> Pillar -> user)
//  7. Register health routes and Pillar routes
func NewE(name string, opts ...Option) (*Atlas, error) {
	a := &Atlas{
		name:        name,
		configName:  "config",
		configPaths: []string{"."},
		envPrefix:   "APP",
		registry:    newPillarRegistry(),
	}

	// 1. Apply options (registers Pillars and collects settings).
	for _, opt := range opts {
		opt(a)
	}

	// 2. Load config.
	v, cfg, unusedCoreKeys, err := loadConfig(a.configName, a.configPaths, a.envPrefix)
	if err != nil {
		return nil, fmt.Errorf("atlas: %w", err)
	}
	a.config = v
	a.coreCfg = cfg

	// 3. Init logger.
	if a.logger == nil {
		var logOpts []log.Option
		if a.coreCfg.Log.Format == "json" {
			logOpts = append(logOpts, log.WithJSON())
		}
		a.logger = log.NewDefault(parseLogLevel(a.coreCfg.Log.Level), logOpts...)
	}
	log.SetGlobal(a.logger)

	// Report any unrecognized keys inside the core config sections now that
	// the logger is ready (or fail fast when WithStrictConfig is enabled).
	if err := reportUnusedKeys("", unusedCoreKeys, a.logger, a.strictConfig); err != nil {
		return nil, err
	}

	// Init i18n bundle.
	a.initI18n()

	// Init HTTP server.
	srv, err := newServerE(a.coreCfg.Server)
	if err != nil {
		return nil, err
	}
	a.srv = srv

	// 4. Init Pillars (in registration order). If a Pillar fails to initialize,
	// unwind already-initialized Pillars in reverse order before returning so
	// connections and background resources do not leak.
	core := newCore(a.name, a.config, a.envPrefix, a.strictConfig, a.logger, a.registry)
	pillars := a.registry.Pillars()
	unwind := func(upto int) {
		unwindCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		for j := upto; j >= 0; j-- {
			_ = pillars[j].Stop(unwindCtx)
		}
		cancel()
	}
	for i, p := range pillars {
		if err := p.Init(core); err != nil {
			unwind(i - 1)
			return nil, fmt.Errorf("atlas: init pillar %q: %w", p.Name(), err)
		}
		a.registry.markInitialized(p.Name())
	}

	// 5. Setup middleware.
	if err := a.setupMiddleware(); err != nil {
		unwind(len(pillars) - 1)
		return nil, err
	}

	// 6. Register health routes.
	a.registerHealthRoutes()

	// 7. Let Pillars register additional routes (e.g. telemetry /metrics).
	group := a.srv.group()
	for _, p := range a.registry.Pillars() {
		if rp, ok := p.(RouteProvider); ok {
			rp.Routes(group)
		}
	}

	return a, nil
}

// Run starts all Pillar Starters, the HTTP server, and blocks until
// a shutdown signal is received.
func (a *Atlas) Run() error {
	return a.run(context.Background())
}

// MustRun starts the application and panics on error.
func (a *Atlas) MustRun() {
	if err := a.Run(); err != nil {
		panic(fmt.Sprintf("atlas: run: %v", err))
	}
}

// Route registers routes on the service's base group.
func (a *Atlas) Route(fn func(*gin.RouterGroup)) *Atlas {
	fn(a.srv.group())
	return a
}

// OnStart registers a lightweight background hook that launches concurrently
// when Run starts, receiving a context cancelled on shutdown. Use this for
// background consumers or workers that do not need a full Pillar.
func (a *Atlas) OnStart(fn func(ctx context.Context) error) *Atlas {
	if fn != nil {
		a.onStart = append(a.onStart, fn)
	}
	return a
}

// OnStop registers a lightweight shutdown hook executed in LIFO order after
// the HTTP server stops and before infrastructure Pillars are stopped (so
// application cleanup can still flush to DB/Redis).
func (a *Atlas) OnStop(fn func(ctx context.Context) error) *Atlas {
	if fn != nil {
		a.onStop = append(a.onStop, fn)
	}
	return a
}

// Engine returns the Gin engine for direct access.
func (a *Atlas) Engine() *gin.Engine {
	return a.srv.engine
}

// Unmarshal deserializes the config section at key into target.
// Supports mapstructure squash and pure environment-variable overrides.
func (a *Atlas) Unmarshal(key string, target any) error {
	return unmarshalSection(a.config, a.envPrefix, key, target, a.logger, a.strictConfig)
}

// Logger returns the initialized logger.
func (a *Atlas) Logger() log.Logger {
	return a.logger
}

// Register adds a Pillar to the registry. This is a convenience method
// that delegates to the underlying pillarRegistry.
// Note: Pillars registered after New() will NOT be auto-initialized;
// prefer using Pillar option functions for standard usage.
func (a *Atlas) Register(p Pillar) {
	a.registry.Register(p)
}

// Use retrieves a registered Pillar by concrete type.
// Panics if no Pillar of the given type is found.
func Use[T Pillar](a *Atlas) T {
	return usePillar[T](a.registry)
}

// TryUse retrieves a registered Pillar by concrete type without panicking.
// Returns the pillar and true if found, zero value and false otherwise.
func TryUse[T Pillar](a *Atlas) (T, bool) {
	return tryUsePillar[T](a.registry)
}

// I18nBundle returns the i18n bundle for registering custom translations.
func (a *Atlas) I18nBundle() *i18n.Bundle {
	return a.i18nBundle
}

// --- internal helpers ---

// initI18n creates the i18n bundle with default translations and sets it as global.
func (a *Atlas) initI18n() {
	defaultLang := language.English
	if a.coreCfg.I18n.Default != "" {
		if tag, err := language.Parse(a.coreCfg.I18n.Default); err == nil {
			defaultLang = tag
		}
	}
	a.i18nBundle = i18n.NewBundle(defaultLang)
	i18n.RegisterDefaults(a.i18nBundle)
	i18n.SetGlobal(a.i18nBundle)
}

func parseLogLevel(s string) log.Level {
	switch s {
	case "debug":
		return log.LevelDebug
	case "warn":
		return log.LevelWarn
	case "error":
		return log.LevelError
	default:
		return log.LevelInfo
	}
}
