package atlas

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// serverConfig holds HTTP server configuration.
type serverConfig struct {
	Port              int           `mapstructure:"port"`
	Name              string        `mapstructure:"name"`
	ReadTimeout       time.Duration `mapstructure:"read_timeout"`
	ReadHeaderTimeout time.Duration `mapstructure:"read_header_timeout"`
	WriteTimeout      time.Duration `mapstructure:"write_timeout"`
	IdleTimeout       time.Duration `mapstructure:"idle_timeout"`
	ShutdownTimeout   time.Duration `mapstructure:"shutdown_timeout"`
	// PreShutdownDelay, if > 0, is how long shutdown() waits after marking the
	// instance draining (so load balancers drain it via /readyz) before it
	// stops the HTTP server. Default 0 disables the delay.
	PreShutdownDelay time.Duration `mapstructure:"pre_shutdown_delay"`
	Mode             string        `mapstructure:"mode"`
	// TrustedProxies lists the CIDRs/IPs of trusted reverse proxies. When set,
	// c.ClientIP() honors X-Forwarded-For from those hops; when empty (default),
	// no proxy is trusted and ClientIP() is the direct socket peer — so clients
	// cannot spoof their IP (and rate limiting) via X-Forwarded-For.
	TrustedProxies []string `mapstructure:"trusted_proxies"`
	// MaxBodyBytes, if > 0, caps the maximum allowed HTTP request body size
	// globally (via http.MaxBytesReader and an early Content-Length check),
	// returning 413 Payload Too Large when exceeded. Default 0 disables the
	// global cap; use atlas.MaxBodyBytes(n) for per-group limits (e.g. strict
	// JSON routes vs. large file uploads).
	MaxBodyBytes int64 `mapstructure:"max_body_bytes"`
}

// server is an internal HTTP server wrapping Gin.
type server struct {
	engine *gin.Engine
	srv    *http.Server
	cfg    serverConfig
}

func newServer(cfg serverConfig) *server {
	s, err := newServerE(cfg)
	if err != nil {
		panic(err.Error())
	}
	return s
}

func newServerE(cfg serverConfig) (*server, error) {
	if cfg.Port == 0 {
		cfg.Port = 8080
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.ReadHeaderTimeout == 0 {
		cfg.ReadHeaderTimeout = 10 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}

	if cfg.Mode != "" {
		switch cfg.Mode {
		case gin.DebugMode, gin.ReleaseMode, gin.TestMode:
			gin.SetMode(cfg.Mode)
		default:
			return nil, fmt.Errorf("atlas: invalid server.mode %q (want %q, %q, or %q)",
				cfg.Mode, gin.DebugMode, gin.ReleaseMode, gin.TestMode)
		}
	}

	engine := gin.New()

	// Trust only the configured reverse proxies. With none configured, trust no
	// proxy so ClientIP() is the direct socket peer and cannot be spoofed via
	// X-Forwarded-For. gin's default (trust everything) is deliberately avoided.
	if err := engine.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, fmt.Errorf("atlas: invalid server.trusted_proxies: %w", err)
	}

	return &server{
		engine: engine,
		cfg:    cfg,
	}, nil
}

// listen binds the server's TCP listener. A successful return means the
// socket is accepting connections, so callers may flip readiness to ready
// only after this succeeds — avoiding a window where /readyz reports ready
// before the listener is up.
func (s *server) listen() (net.Listener, error) {
	s.srv = &http.Server{
		Addr:              fmt.Sprintf(":%d", s.cfg.Port),
		Handler:           s.engine,
		ReadTimeout:       s.cfg.ReadTimeout,
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
	}

	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return nil, fmt.Errorf("atlas: server listen: %w", err)
	}
	return ln, nil
}

// serve serves requests on the bound listener until the server is shut down.
func (s *server) serve(ln net.Listener) error {
	if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("atlas: server serve: %w", err)
	}
	return nil
}

func (s *server) shutdown(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, s.cfg.ShutdownTimeout)
	defer cancel()
	return s.srv.Shutdown(shutdownCtx)
}

func (s *server) group(middlewares ...gin.HandlerFunc) *gin.RouterGroup {
	basePath := s.cfg.Name
	if basePath == "" {
		basePath = "/"
	}
	return s.engine.Group(basePath, middlewares...)
}
