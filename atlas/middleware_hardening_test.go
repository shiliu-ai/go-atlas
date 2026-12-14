package atlas

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

type captureEntry struct {
	ctx    context.Context
	level  string
	msg    string
	fields map[string]any
}

type captureLogger struct {
	mu      sync.Mutex
	entries []captureEntry
}

func (l *captureLogger) record(ctx context.Context, level, msg string, fields []log.Field) {
	m := make(map[string]any, len(fields))
	for _, f := range fields {
		m[f.Key] = f.Value
	}
	l.mu.Lock()
	l.entries = append(l.entries, captureEntry{ctx: ctx, level: level, msg: msg, fields: m})
	l.mu.Unlock()
}

func (l *captureLogger) Debug(ctx context.Context, msg string, fields ...log.Field) {
	l.record(ctx, "debug", msg, fields)
}
func (l *captureLogger) Info(ctx context.Context, msg string, fields ...log.Field) {
	l.record(ctx, "info", msg, fields)
}
func (l *captureLogger) Warn(ctx context.Context, msg string, fields ...log.Field) {
	l.record(ctx, "warn", msg, fields)
}
func (l *captureLogger) Error(ctx context.Context, msg string, fields ...log.Field) {
	l.record(ctx, "error", msg, fields)
}
func (l *captureLogger) WithFields(...log.Field) log.Logger { return l }

// --- CORS tests ---

func TestCORS_WildcardDoesNotReflectOrAllowCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(corsMiddleware(normalizeCORSConfig(corsConfig{})))
	engine.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://evil.example")
	engine.ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "*")
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want empty on wildcard", got)
	}
}

func TestCORS_PanicsOnWildcardWithCredentials(t *testing.T) {
	for _, origin := range []string{"*", " * "} {
		t.Run(origin, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic when allow_origins contains %q with allow_credentials=true", origin)
				}
			}()
			_ = normalizeCORSConfig(corsConfig{
				AllowOrigins:     []string{origin},
				AllowCredentials: true,
			})
		})
	}
}

func TestCORS_ExplicitOriginWithCredentialsAndDefaults(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Only specify allow_origins and allow_credentials; methods/headers/max_age
	// must be populated from defaults.
	cfg := normalizeCORSConfig(corsConfig{
		AllowOrigins:     []string{" https://app.example.com "},
		ExposeHeaders:    []string{"X-Request-ID"},
		AllowCredentials: true,
	})
	engine := gin.New()
	engine.Use(corsMiddleware(cfg))
	engine.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	// 1. Allowed origin preflight (OPTIONS): carries preflight headers + Vary.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/ping", nil)
	req.Header.Set("Origin", "https://app.example.com")
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("ACAO = %q, want https://app.example.com", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("ACAC = %q, want true", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Fatal("ACAM should inherit default methods when omitted")
	}
	if !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Origin") {
		t.Fatalf("expected Vary: Origin, got %v", w.Header().Values("Vary"))
	}

	// 2. Allowed origin actual request (GET): carries Expose-Headers, not preflight-only headers.
	wGet := httptest.NewRecorder()
	reqGet := httptest.NewRequest(http.MethodGet, "/ping", nil)
	reqGet.Header.Set("Origin", "https://app.example.com")
	engine.ServeHTTP(wGet, reqGet)

	if got := wGet.Header().Get("Access-Control-Expose-Headers"); got != "X-Request-ID" {
		t.Fatalf("ACEH = %q, want X-Request-ID", got)
	}
	if got := wGet.Header().Get("Access-Control-Allow-Methods"); got != "" {
		t.Fatalf("GET response should not carry preflight-only ACAM, got %q", got)
	}

	// 3. Disallowed origin gets no CORS headers, but still carries Vary: Origin for caches.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req2.Header.Set("Origin", "https://attacker.example")
	engine.ServeHTTP(w2, req2)
	if got := w2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin got ACAO = %q", got)
	}
	if got := w2.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("disallowed origin got ACAC = %q", got)
	}
	if !strings.Contains(strings.Join(w2.Header().Values("Vary"), ","), "Origin") {
		t.Fatalf("disallowed origin must still include Vary: Origin, got %v", w2.Header().Values("Vary"))
	}

	// 4. Same-origin / no-Origin request under explicit allow-list also carries Vary: Origin.
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	engine.ServeHTTP(w3, req3)
	if !strings.Contains(strings.Join(w3.Header().Values("Vary"), ","), "Origin") {
		t.Fatalf("no-Origin request under allow-list must include Vary: Origin, got %v", w3.Header().Values("Vary"))
	}
}

func TestCORS_ExplicitOriginCredentialsOffByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := normalizeCORSConfig(corsConfig{
		AllowOrigins: []string{"https://app.example.com"},
	})
	engine := gin.New()
	engine.Use(corsMiddleware(cfg))
	engine.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://app.example.com")
	engine.ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("ACAO = %q, want https://app.example.com", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("ACAC = %q, want empty when allow_credentials is false", got)
	}
}

// --- Logging query redaction tests ---

func TestLoggingMiddleware_RedactsSensitiveQueryParams(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := &captureLogger{}
	engine := gin.New()
	engine.Use(loggingMiddleware(logger))
	var seenRawQuery string
	engine.GET("/oauth/callback", func(c *gin.Context) {
		seenRawQuery = c.Request.URL.RawQuery
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=oauthsecret&token=toksecret&page=3", nil)
	engine.ServeHTTP(w, req)

	// Handler must still see the real query parameters.
	if seenRawQuery != "code=oauthsecret&token=toksecret&page=3" {
		t.Fatalf("handler saw mutated raw query: %q", seenRawQuery)
	}

	if len(logger.entries) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(logger.entries))
	}
	loggedPath, _ := logger.entries[0].fields["path"].(string)
	if strings.Contains(loggedPath, "oauthsecret") || strings.Contains(loggedPath, "toksecret") {
		t.Fatalf("sensitive query parameter leaked into access log: %q", loggedPath)
	}
	if !strings.Contains(loggedPath, "REDACTED") || !strings.Contains(loggedPath, "page=3") {
		t.Fatalf("expected redacted marker and safe param in logged path, got %q", loggedPath)
	}
}

// --- PreMiddlewareProvider ordering tests ---

type preMiddlewarePillar struct {
	name  string
	calls int
}

func (p *preMiddlewarePillar) Name() string                 { return p.name }
func (p *preMiddlewarePillar) Init(_ *Core) error           { return nil }
func (p *preMiddlewarePillar) Stop(_ context.Context) error { return nil }
func (p *preMiddlewarePillar) Middleware() []gin.HandlerFunc {
	// Should NOT be mounted a second time when PreMiddlewareProvider is implemented.
	return []gin.HandlerFunc{func(c *gin.Context) {
		p.calls++
		c.Next()
	}}
}
func (p *preMiddlewarePillar) PreMiddleware() []gin.HandlerFunc {
	return []gin.HandlerFunc{func(c *gin.Context) {
		p.calls++
		saved := c.Request.Context()
		// Mimic otelgin: attach trace_id for the duration of c.Next(), then restore.
		c.Request = c.Request.WithContext(log.WithTraceID(saved, "trace-from-pre-mw"))
		defer func() {
			c.Request = c.Request.WithContext(saved)
		}()
		c.Next()
	}}
}

func TestPreMiddlewareProvider_WrapsLoggingAndRunsOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := &captureLogger{}
	p := &preMiddlewarePillar{name: "fake-telemetry"}

	a := New("pre-mw-test",
		WithConfigPaths(t.TempDir()),
		WithLogger(logger),
		func(a *Atlas) { a.Register(p) },
	)
	a.Route(func(r *gin.RouterGroup) {
		r.GET("/hello", func(c *gin.Context) { c.String(http.StatusOK, "hi") })
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/hello", nil)
	a.Engine().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if p.calls != 1 {
		t.Fatalf("PreMiddlewareProvider ran %d times, want 1 (must not double-mount Middleware())", p.calls)
	}

	var foundLog bool
	for _, e := range logger.entries {
		if e.msg == "request" {
			foundLog = true
			if got := log.TraceIDFromContext(e.ctx); got != "trace-from-pre-mw" {
				t.Fatalf("loggingMiddleware saw trace_id = %q, want %q (PreMiddleware must wrap Logging)", got, "trace-from-pre-mw")
			}
		}
	}
	if !foundLog {
		t.Fatal("expected access log entry")
	}
}

// --- Server default timeouts & lifecycle error propagation ---

func TestServerDefaultTimeouts(t *testing.T) {
	s := newServer(serverConfig{})
	if s.cfg.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", s.cfg.ReadHeaderTimeout)
	}
	if s.cfg.IdleTimeout != 60*time.Second {
		t.Fatalf("IdleTimeout = %v, want 60s", s.cfg.IdleTimeout)
	}
}

type failingStarterPillar struct {
	name      string
	err       error
	cancelled chan struct{}
}

func (p *failingStarterPillar) Name() string                 { return p.name }
func (p *failingStarterPillar) Init(_ *Core) error           { return nil }
func (p *failingStarterPillar) Stop(_ context.Context) error { return nil }
func (p *failingStarterPillar) Start(ctx context.Context) error {
	if p.err != nil {
		return p.err
	}
	<-ctx.Done()
	close(p.cancelled)
	return nil
}

func TestRun_PropagatesStarterErrorAndCancelsSiblings(t *testing.T) {
	boom := errors.New("starter exploded")
	watcher := &failingStarterPillar{name: "watcher", cancelled: make(chan struct{})}
	failer := &failingStarterPillar{name: "failer", err: boom}

	a := &Atlas{
		name:     "run-err-test",
		srv:      newServer(serverConfig{Port: 0}),
		registry: newPillarRegistry(),
		logger:   log.NewDefault(log.LevelError),
	}
	a.registry.Register(watcher)
	a.registry.Register(failer)

	err := a.run(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("run() error = %v, want wrapped %v", err, boom)
	}

	select {
	case <-watcher.cancelled:
	case <-time.After(time.Second):
		t.Fatal("sibling Starter context was not cancelled on shutdown")
	}
}

type ctxReturningStarter struct {
	name    string
	started chan struct{}
}

func (p *ctxReturningStarter) Name() string                 { return p.name }
func (p *ctxReturningStarter) Init(_ *Core) error           { return nil }
func (p *ctxReturningStarter) Stop(_ context.Context) error { return nil }
func (p *ctxReturningStarter) Start(ctx context.Context) error {
	close(p.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestRun_ParentContextCancelIgnoresStarterContextCanceled(t *testing.T) {
	starter := &ctxReturningStarter{name: "ctx-watcher", started: make(chan struct{})}
	a := &Atlas{
		name:     "cancel-test",
		srv:      newServer(serverConfig{Port: 0}),
		registry: newPillarRegistry(),
		logger:   log.NewDefault(log.LevelError),
	}
	a.registry.Register(starter)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- a.run(ctx)
	}()

	<-starter.started
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run() returned error on graceful ctx cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit after parent ctx cancellation")
	}
}

func TestMaxBodyBytesMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(MaxBodyBytes(10))
	engine.POST("/echo", func(c *gin.Context) {
		b, err := io.ReadAll(c.Request.Body)
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				c.Status(http.StatusRequestEntityTooLarge)
				return
			}
			c.Status(http.StatusBadRequest)
			return
		}
		c.String(http.StatusOK, string(b))
	})

	// Within limit passes.
	w1 := httptest.NewRecorder()
	engine.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("1234567890")))
	if w1.Code != http.StatusOK {
		t.Fatalf("within limit status = %d, want 200", w1.Code)
	}

	// Known ContentLength > limit is rejected immediately with 413.
	w2 := httptest.NewRecorder()
	engine.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("12345678901")))
	if w2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("exceeded ContentLength status = %d, want 413", w2.Code)
	}

	// Unknown ContentLength (chunked, -1) is still enforced via http.MaxBytesReader.
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/echo", io.NopCloser(strings.NewReader("12345678901")))
	req3.ContentLength = -1
	engine.ServeHTTP(w3, req3)
	if w3.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked exceeded status = %d, want 413", w3.Code)
	}
}
