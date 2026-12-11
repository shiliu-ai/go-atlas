package atlas

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/response"
)

// --- Pillar TryResolve & Init unwind tests ---

type providerIface interface {
	Pillar
	Token() string
}

type providerPillar struct {
	name    string
	token   string
	stopped bool
}

func (p *providerPillar) Name() string { return p.name }
func (p *providerPillar) Init(_ *Core) error {
	p.token = "initialized-token"
	return nil
}
func (p *providerPillar) Stop(_ context.Context) error {
	p.stopped = true
	return nil
}
func (p *providerPillar) Token() string { return p.token }

type consumerPillar struct {
	name          string
	resolvedToken string
	sawFuture     bool
	failInit      bool
}

func (p *consumerPillar) Name() string { return p.name }
func (p *consumerPillar) Init(core *Core) error {
	if prov, ok := TryResolve[providerIface](core); ok {
		p.resolvedToken = prov.Token()
	}
	if _, ok := TryResolve[*latePillar](core); ok {
		p.sawFuture = true
	}
	if p.failInit {
		return errors.New(errors.CodeInternal, "consumer failed")
	}
	return nil
}
func (p *consumerPillar) Stop(_ context.Context) error { return nil }

type latePillar struct{}

func (p *latePillar) Name() string                 { return "late" }
func (p *latePillar) Init(_ *Core) error           { return nil }
func (p *latePillar) Stop(_ context.Context) error { return nil }

func TestTryResolve_OnlyReturnsInitializedPillars(t *testing.T) {
	prov := &providerPillar{name: "prov"}
	cons := &consumerPillar{name: "cons"}
	late := &latePillar{}

	_ = New("resolve-test",
		WithConfigPaths(t.TempDir()),
		func(a *Atlas) { a.Register(prov) },
		func(a *Atlas) { a.Register(cons) },
		func(a *Atlas) { a.Register(late) },
	)

	if cons.resolvedToken != "initialized-token" {
		t.Fatalf("resolvedToken = %q, want %q", cons.resolvedToken, "initialized-token")
	}
	if cons.sawFuture {
		t.Fatal("TryResolve returned a Pillar that had not been initialized yet")
	}
}

func TestNew_UnwindsInitializedPillarsOnFailure(t *testing.T) {
	prov := &providerPillar{name: "prov"}
	cons := &consumerPillar{name: "cons", failInit: true}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on failing pillar Init")
			}
		}()
		_ = New("unwind-test",
			WithConfigPaths(t.TempDir()),
			func(a *Atlas) { a.Register(prov) },
			func(a *Atlas) { a.Register(cons) },
		)
	}()

	if !prov.stopped {
		t.Fatal("earlier initialized Pillar was not stopped when a subsequent Pillar failed Init")
	}
}

// --- Config env interpolation & env-only Unmarshal tests ---

func TestExpandEnvBraced(t *testing.T) {
	t.Setenv("ATLAS_HOST", "db.internal")
	t.Setenv("ATLAS_EMPTY", "")

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"simple var", "host: ${ATLAS_HOST}", "host: db.internal"},
		{"unset var", "x: ${ATLAS_UNSET_XYZ}", "x: "},
		{"colon-dash unset", "addr: ${ATLAS_UNSET_XYZ:-127.0.0.1:6379}", "addr: 127.0.0.1:6379"},
		{"colon-dash empty", "addr: ${ATLAS_EMPTY:-fallback}", "addr: fallback"},
		{"colon-dash set", "addr: ${ATLAS_HOST:-fallback}", "addr: db.internal"},
		{"dash empty stays empty", "v: ${ATLAS_EMPTY-fallback}", "v: "},
		{"dash unset uses default", "v: ${ATLAS_UNSET_XYZ-fallback}", "v: fallback"},
		{"dash default containing colon-dash", "v: ${ATLAS_UNSET_XYZ-foo:-bar}", "v: foo:-bar"},
		{"escaped dollar-brace", "raw: $${ATLAS_HOST}", "raw: ${ATLAS_HOST}"},
		{"bare dollar untouched", "hash: $2a$10$ATLAS_HOST", "hash: $2a$10$ATLAS_HOST"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := expandEnvBraced(tc.in); got != tc.want {
				t.Fatalf("expandEnvBraced(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestConfig_YAMLInterpolationAndEnvOnlyUnmarshal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("YAML_REDIS_HOST", "redis.prod")
	t.Setenv("APP_SERVER_PORT", "19090")
	t.Setenv("APP_CUSTOM_HOST", "env-only.internal")
	t.Setenv("APP_CUSTOM_PORT", "5432")
	t.Setenv("APP_EMBED_NAME", "squashed-name")

	yamlContent := `
interpolated:
  addr: "${YAML_REDIS_HOST}:${YAML_REDIS_PORT:-6379}"
  password: "$2a$10$notexpanded"
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New("cfg-test", WithConfigPaths(dir))

	// Core config should pick up APP_SERVER_PORT even though server: is omitted from YAML.
	if a.coreCfg.Server.Port != 19090 {
		t.Fatalf("core server port = %d, want 19090 from APP_SERVER_PORT", a.coreCfg.Server.Port)
	}

	// YAML ${VAR} and ${VAR:-default} interpolation with bare $ preserved.
	var interp struct {
		Addr     string `mapstructure:"addr"`
		Password string `mapstructure:"password"`
	}
	if err := a.Unmarshal("interpolated", &interp); err != nil {
		t.Fatalf("Unmarshal interpolated: %v", err)
	}
	if interp.Addr != "redis.prod:6379" {
		t.Fatalf("interp.Addr = %q, want redis.prod:6379", interp.Addr)
	}
	if interp.Password != "$2a$10$notexpanded" {
		t.Fatalf("bare $ password corrupted: %q", interp.Password)
	}

	// Pure env-var Unmarshal when the section does not exist in YAML at all.
	var custom struct {
		Host string `mapstructure:"host"`
		Port int    `mapstructure:"port"`
	}
	if err := a.Unmarshal("custom", &custom); err != nil {
		t.Fatalf("Unmarshal env-only custom: %v", err)
	}
	if custom.Host != "env-only.internal" || custom.Port != 5432 {
		t.Fatalf("custom = %+v, want {Host:env-only.internal Port:5432}", custom)
	}

	// Squashed embedded struct works in Unmarshal too.
	type base struct {
		Name string `mapstructure:"name"`
	}
	var embedded struct {
		base `mapstructure:",squash"`
	}
	if err := a.Unmarshal("embed", &embedded); err != nil {
		t.Fatalf("Unmarshal squashed embed: %v", err)
	}
	if embedded.Name != "squashed-name" {
		t.Fatalf("embedded.Name = %q, want squashed-name", embedded.Name)
	}

	// Truly missing section (neither YAML nor env) returns wrapped ErrConfigNotFound.
	err := a.Unmarshal("missing_section", &custom)
	if !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("missing section err = %v, want wrapped ErrConfigNotFound", err)
	}
}

func TestCollectStructKeys_HandlesSelfReferentialStructs(t *testing.T) {
	type node struct {
		Name  string `mapstructure:"name"`
		Next  *node  `mapstructure:"next"`
		Child *node  `mapstructure:"child"`
	}
	keys := collectStructKeys(reflect.TypeOf(node{}), "")
	if len(keys) != 1 || keys[0] != "name" {
		t.Fatalf("keys = %v, want [name]", keys)
	}
}

// --- Wide-event error logging deduplication tests ---

func TestLoggingMiddleware_DeduplicatesResponseErr(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := &captureLogger{}

	a := New("log-dedup-test",
		WithConfigPaths(t.TempDir()),
		WithLogger(logger),
	)
	a.Route(func(r *gin.RouterGroup) {
		r.GET("/notfound", func(c *gin.Context) {
			response.Err(c, errors.New(errors.CodeNotFound, "user missing"))
		})
		r.GET("/boom", func(c *gin.Context) {
			response.Err(c, errors.New(errors.CodeInternal, "db down"))
		})
		r.GET("/biz", func(c *gin.Context) {
			response.Err(c, errors.New(errors.Code(100001), "insufficient funds"))
		})
	})

	cases := []struct {
		path       string
		wantStatus int
		wantLevel  string
		wantCode   errors.Code
		wantErrSub string
	}{
		{"/notfound", http.StatusNotFound, "warn", errors.CodeNotFound, "user missing"},
		{"/boom", http.StatusInternalServerError, "error", errors.CodeInternal, "db down"},
		{"/biz", http.StatusOK, "warn", errors.Code(100001), "insufficient funds"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			logger.mu.Lock()
			logger.entries = nil
			logger.mu.Unlock()

			w := httptest.NewRecorder()
			a.Engine().ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}

			logger.mu.Lock()
			entries := append([]captureEntry(nil), logger.entries...)
			logger.mu.Unlock()

			if len(entries) != 1 {
				t.Fatalf("expected exactly 1 consolidated log entry, got %d: %+v", len(entries), entries)
			}
			e := entries[0]
			if e.level != tc.wantLevel {
				t.Errorf("level = %q, want %q", e.level, tc.wantLevel)
			}
			if gotCode, _ := e.fields["code"].(errors.Code); gotCode != tc.wantCode {
				t.Errorf("code = %v, want %v", e.fields["code"], tc.wantCode)
			}
			if gotErr, _ := e.fields["error"].(string); !strings.Contains(gotErr, tc.wantErrSub) {
				t.Errorf("error field = %q, want substring %q", gotErr, tc.wantErrSub)
			}
		})
	}
}

// --- Concurrent & timeout-bounded /healthz tests ---

type slowHealthPillar struct {
	name    string
	delay   time.Duration
	doPanic bool
}

func (p *slowHealthPillar) Name() string                 { return p.name }
func (p *slowHealthPillar) Init(_ *Core) error           { return nil }
func (p *slowHealthPillar) Stop(_ context.Context) error { return nil }
func (p *slowHealthPillar) Health(ctx context.Context) error {
	if p.doPanic {
		panic("health check exploded")
	}
	select {
	case <-time.After(p.delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHealthz_RunsConcurrentlyAndEnforcesTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("concurrent execution", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("health:\n  show_details: true\n  timeout: 1s\n"), 0o644)

		a := New("health-concurrent",
			WithConfigPaths(dir),
			WithLogger(&captureLogger{}),
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "p1", delay: 60 * time.Millisecond}) },
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "p2", delay: 60 * time.Millisecond}) },
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "p3", delay: 60 * time.Millisecond}) },
		)

		start := time.Now()
		w := httptest.NewRecorder()
		a.Engine().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		elapsed := time.Since(start)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", w.Code, w.Body.String())
		}
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("health checks appear serial: took %v for three 60ms checks", elapsed)
		}
	})

	t.Run("timeout and panic isolation", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("health:\n  show_details: true\n  timeout: 50ms\n"), 0o644)

		a := New("health-timeout",
			WithConfigPaths(dir),
			WithLogger(&captureLogger{}),
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "hung", delay: 2 * time.Second}) },
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "panicker", doPanic: true}) },
			func(a *Atlas) { a.Register(&slowHealthPillar{name: "fast", delay: 5 * time.Millisecond}) },
		)

		start := time.Now()
		w := httptest.NewRecorder()
		a.Engine().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		elapsed := time.Since(start)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", w.Code)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("hung health check was not bounded by 50ms timeout: took %v", elapsed)
		}

		var body struct {
			Status  string                  `json:"status"`
			Pillars map[string]pillarStatus `json:"pillars"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if body.Pillars["hung"].Status != "unhealthy" || body.Pillars["panicker"].Status != "unhealthy" || body.Pillars["fast"].Status != "healthy" {
			t.Fatalf("unexpected pillar statuses: %+v", body.Pillars)
		}
	})
}

// --- NewE, OnStart/OnStop, and RateLimiterProvider tests ---

func TestNewE_ReturnsErrorInsteadOfPanicking(t *testing.T) {
	dir := t.TempDir()
	// Wildcard CORS + allow_credentials must return error from NewE rather than panic,
	// and unwind earlier initialized Pillars.
	yamlContent := "middleware:\n  cors:\n    allow_origins: [\"*\"]\n    allow_credentials: true\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &providerPillar{name: "prov"}
	a, err := NewE("newe-test",
		WithConfigPaths(dir),
		func(a *Atlas) { a.Register(prov) },
	)
	if err == nil || a != nil {
		t.Fatalf("NewE = (%v, %v), want (nil, error)", a, err)
	}
	if !prov.stopped {
		t.Fatal("NewE did not unwind initialized pillar when middleware validation failed")
	}
}

type orderRecordingPillar struct {
	name  string
	order *[]string
}

func (p *orderRecordingPillar) Name() string       { return p.name }
func (p *orderRecordingPillar) Init(_ *Core) error { return nil }
func (p *orderRecordingPillar) Stop(_ context.Context) error {
	*p.order = append(*p.order, "pillar:"+p.name)
	return nil
}

func TestLifecycle_OnStartAndOnStopOrdering(t *testing.T) {
	var stopOrder []string
	started := make(chan struct{})

	a, err := NewE("hooks-test",
		WithConfigPaths(t.TempDir()),
		WithLogger(&captureLogger{}),
		func(a *Atlas) { a.Register(&orderRecordingPillar{name: "db", order: &stopOrder}) },
		WithOnStart(func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			// Simulate flushing an in-flight batch before exiting; shutdown
			// must wait for this before running OnStop and stopping Pillars.
			time.Sleep(30 * time.Millisecond)
			stopOrder = append(stopOrder, "onStart:done")
			return ctx.Err()
		}),
		WithOnStop(func(_ context.Context) error {
			stopOrder = append(stopOrder, "hook:1")
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}
	a.OnStop(func(_ context.Context) error {
		stopOrder = append(stopOrder, "hook:2")
		return nil
	})
	a.srv = newServer(serverConfig{Port: 0})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- a.run(ctx) }()

	<-started
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run() returned error on graceful stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit")
	}

	// OnStart finishes flushing -> OnStop hooks run in LIFO order -> Pillars stop.
	want := []string{"onStart:done", "hook:2", "hook:1", "pillar:db"}
	if !reflect.DeepEqual(stopOrder, want) {
		t.Fatalf("stopOrder = %v, want %v", stopOrder, want)
	}
}

func TestLifecycle_HungOnStartIsBoundedByShutdownTimeout(t *testing.T) {
	var stopOrder []string
	started := make(chan struct{})
	unblock := make(chan struct{})
	defer close(unblock)

	a, err := NewE("hung-onstart-test",
		WithConfigPaths(t.TempDir()),
		WithLogger(&captureLogger{}),
		func(a *Atlas) { a.Register(&orderRecordingPillar{name: "db", order: &stopOrder}) },
		WithOnStart(func(_ context.Context) error {
			close(started)
			<-unblock // ignores ctx cancellation
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}
	a.srv = newServer(serverConfig{Port: 0, ShutdownTimeout: 60 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- a.run(ctx) }()

	<-started
	start := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown hung indefinitely waiting for wedged OnStart hook")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("shutdown took %v, expected bounded by 60ms ShutdownTimeout", elapsed)
	}
	if len(stopOrder) != 1 || stopOrder[0] != "pillar:db" {
		t.Fatalf("stopOrder = %v, want [pillar:db]", stopOrder)
	}
}

type stubRateLimiterPillar struct {
	allow bool
	calls int
}

func (p *stubRateLimiterPillar) Name() string                 { return "ratelimit" }
func (p *stubRateLimiterPillar) Init(_ *Core) error           { return nil }
func (p *stubRateLimiterPillar) Stop(_ context.Context) error { return nil }
func (p *stubRateLimiterPillar) Allow(_ context.Context, _ string) (bool, error) {
	p.calls++
	return p.allow, nil
}
func (p *stubRateLimiterPillar) RateLimiter() RateLimiter { return p }

func TestRateLimiterProvider_WiredAutomatically(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rlp := &stubRateLimiterPillar{allow: false}

	a, err := NewE("rl-provider-test",
		WithConfigPaths(t.TempDir()),
		WithLogger(&captureLogger{}),
		func(a *Atlas) { a.Register(rlp) },
	)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}
	a.Route(func(r *gin.RouterGroup) {
		r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	})

	w := httptest.NewRecorder()
	a.Engine().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 from RateLimiterProvider pillar", w.Code)
	}
	if rlp.calls != 1 {
		t.Fatalf("RateLimiterProvider Allow calls = %d, want 1", rlp.calls)
	}
}
