package serviceclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/atlas"
	"github.com/shiliu-ai/go-atlas/pillar/httpclient"
)

// Pillar returns an atlas.Option that registers the serviceclient Pillar.
func Pillar(opts ...Option) atlas.Option {
	return func(a *atlas.Atlas) {
		m := &Manager{}
		for _, opt := range opts {
			opt(m)
		}
		a.Register(m)
	}
}

// Of retrieves the serviceclient Manager from an Atlas instance.
func Of(a *atlas.Atlas) *Manager {
	return atlas.Use[*Manager](a)
}

// Option configures the serviceclient Pillar.
type Option func(*Manager)

// WithForwardHeaders adds extra incoming request headers to forward
// automatically to downstream service calls (in addition to Authorization,
// Accept-Language, X-Request-ID, and X-Trace-ID).
func WithForwardHeaders(headers ...string) Option {
	return func(m *Manager) {
		m.forwardHeaders = append(m.forwardHeaders, headers...)
	}
}

// Ensure interface compliance.
var _ atlas.Pillar = (*Manager)(nil)
var _ atlas.MiddlewareProvider = (*Manager)(nil)

func (m *Manager) Name() string { return "services" }

func (m *Manager) Init(core *atlas.Core) error {
	var services map[string]ServiceConfig
	if err := core.Unmarshal("services", &services); err != nil {
		return fmt.Errorf("services: %w", err)
	}

	// Read httpclient defaults for fallback (optional section).
	var defaults httpclient.Config
	if err := core.Unmarshal("httpclient", &defaults); err != nil && !errors.Is(err, atlas.ErrConfigNotFound) {
		return fmt.Errorf("services: httpclient defaults: %w", err)
	}

	logger := core.Logger("serviceclient")
	if logger == nil {
		logger = log.Global()
	}

	// Share one HTTP Transport across all downstream service clients: reuse the
	// httpclient Pillar's pool when registered earlier, otherwise create a single
	// shared pool from the httpclient defaults.
	var sharedTransport http.RoundTripper
	if hc, ok := atlas.TryResolve[*httpclient.Client](core); ok && hc != nil {
		sharedTransport = hc.Transport()
	}
	if sharedTransport == nil {
		sharedTransport = httpclient.NewClient(defaults, logger).Transport()
	}

	m.clients = make(map[string]*Client, len(services))
	m.defaults = defaults
	m.logger = logger

	for name, cfg := range services {
		m.clients[name] = newClient(name, cfg, defaults, sharedTransport, logger)
	}
	return nil
}

func (m *Manager) Stop(_ context.Context) error {
	return nil
}

// Middleware returns the ForwardHeaders middleware for automatic header propagation.
func (m *Manager) Middleware() []gin.HandlerFunc {
	return []gin.HandlerFunc{ForwardHeaders(m.forwardHeaders...)}
}
