package ratelimit

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// stubScriptHook intercepts EVAL/EVALSHA commands on a go-redis client so
// RedisLimiter and Middleware can be tested deterministically without a live
// Redis server.
type stubScriptHook struct {
	mu      sync.Mutex
	counts  map[string]int64
	lastKey string
	failErr error
}

func newStubScriptHook() *stubScriptHook {
	return &stubScriptHook{counts: make(map[string]int64)}
}

func (h *stubScriptHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("unexpected dial in stubbed test")
	}
}

func (h *stubScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.failErr != nil {
			cmd.SetErr(h.failErr)
			return h.failErr
		}
		args := cmd.Args()
		// EVALSHA <sha> <numkeys> <key> <windowMS> <limit>
		if len(args) >= 6 {
			key, _ := args[3].(string)
			h.lastKey = key
			windowMS, _ := strconv.ParseInt(args[4].(string), 10, 64)
			var limit int64
			switch v := args[5].(type) {
			case int:
				limit = int64(v)
			case int64:
				limit = v
			}
			h.counts[key]++
			c := h.counts[key]
			rem := limit - c
			if rem < 0 {
				rem = 0
			}
			allowed := int64(1)
			if c > limit {
				allowed = 0
			}
			if rc, ok := cmd.(*redis.Cmd); ok {
				rc.SetVal([]any{allowed, rem, windowMS})
			}
		}
		return nil
	}
}

func (h *stubScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func newStubLimiter(t *testing.T, hook *stubScriptHook) *RedisLimiter {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	client.AddHook(hook)
	t.Cleanup(func() { _ = client.Close() })

	rl, err := NewWithClient(client, 100, time.Minute, "rl:")
	if err != nil {
		t.Fatalf("NewWithClient: %v", err)
	}
	return rl
}

func TestRouteMiddleware_EnforcesLimitHeadersAndIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hook := newStubScriptHook()
	rl := newStubLimiter(t, hook)

	r := gin.New()
	r.POST("/v1/login", rl.Middleware(2, 30*time.Second, WithLogger(log.NewDefault(log.LevelError))), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/v1/items/:id", rl.Middleware(1, 10*time.Second, WithLogger(log.NewDefault(log.LevelError))), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}

	// 1st POST /v1/login -> 200, remaining 1
	w1 := req(http.MethodPost, "/v1/login")
	if w1.Code != http.StatusOK {
		t.Fatalf("1st login status = %d, want 200", w1.Code)
	}
	if w1.Header().Get("X-RateLimit-Limit") != "2" || w1.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("unexpected headers: limit=%q rem=%q", w1.Header().Get("X-RateLimit-Limit"), w1.Header().Get("X-RateLimit-Remaining"))
	}
	if w1.Header().Get("Retry-After") != "" {
		t.Fatalf("unexpected Retry-After on 200: %q", w1.Header().Get("Retry-After"))
	}

	// 2nd POST /v1/login -> 200, remaining 0
	w2 := req(http.MethodPost, "/v1/login")
	if w2.Code != http.StatusOK || w2.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("2nd login status=%d rem=%q", w2.Code, w2.Header().Get("X-RateLimit-Remaining"))
	}

	// 3rd POST /v1/login -> 429 with Retry-After: 30
	w3 := req(http.MethodPost, "/v1/login")
	if w3.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd login status = %d, want 429", w3.Code)
	}
	if got := w3.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}

	// Different route template shares the same pool with an independent bucket
	// and uses Gin's template (/v1/items/:id) rather than raw IDs.
	w4 := req(http.MethodGet, "/v1/items/123")
	if w4.Code != http.StatusOK {
		t.Fatalf("items/123 status = %d, want 200", w4.Code)
	}
	w5 := req(http.MethodGet, "/v1/items/456")
	if w5.Code != http.StatusTooManyRequests {
		t.Fatalf("items/456 should share /v1/items/:id template bucket and hit 429, got %d", w5.Code)
	}
}

func TestRouteMiddleware_ScopeHeaderAndBypass(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hook := newStubScriptHook()
	rl := newStubLimiter(t, hook)

	sharedMW := rl.Middleware(1, time.Minute,
		WithScope("otp"),
		WithKeyFunc(ByHeader("X-API-Key")),
		WithLogger(log.NewDefault(log.LevelError)),
	)

	r := gin.New()
	r.POST("/sms", sharedMW, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/voice", sharedMW, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/bypass", rl.Middleware(1, time.Minute, WithKeyFunc(func(*gin.Context) string { return "" })), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req1 := httptest.NewRequest(http.MethodPost, "/sms", nil)
	req1.Header.Set("X-API-Key", "key-a")
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("/sms status = %d, want 200", w1.Code)
	}

	// Same scope + same API key hits the shared quota on /voice.
	req2 := httptest.NewRequest(http.MethodPost, "/voice", nil)
	req2.Header.Set("X-API-Key", "key-a")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("/voice with same scope+key should return 429, got %d", w2.Code)
	}

	// Different API key is independent.
	req3 := httptest.NewRequest(http.MethodPost, "/voice", nil)
	req3.Header.Set("X-API-Key", "key-b")
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("/voice with different key should return 200, got %d", w3.Code)
	}

	// Empty key bypasses limiting entirely.
	for range 3 {
		wb := httptest.NewRecorder()
		r.ServeHTTP(wb, httptest.NewRequest(http.MethodGet, "/bypass", nil))
		if wb.Code != http.StatusOK {
			t.Fatalf("/bypass returned %d, want 200", wb.Code)
		}
	}
}

func TestRouteMiddleware_BackendErrorFailsOpen(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hook := newStubScriptHook()
	hook.failErr = errors.New("redis unavailable")
	rl := newStubLimiter(t, hook)

	r := gin.New()
	r.GET("/ping", rl.Middleware(1, time.Minute, WithLogger(log.NewDefault(log.LevelError))), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected fail-open 200 on Redis error, got %d", w.Code)
	}
}

func TestAllowLimit_Validation(t *testing.T) {
	hook := newStubScriptHook()
	rl := newStubLimiter(t, hook)

	if _, err := rl.AllowLimit(context.Background(), "k", 0, time.Minute); err == nil {
		t.Fatal("expected error for rate <= 0")
	}
	if _, err := rl.AllowLimit(context.Background(), "k", 1, time.Microsecond); err == nil {
		t.Fatal("expected error for window < 1ms")
	}
}

func TestMiddleware_InvalidConfigPanics(t *testing.T) {
	hook := newStubScriptHook()
	rl := newStubLimiter(t, hook)

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}

	var nilRL *RedisLimiter
	assertPanics("nil limiter", func() { nilRL.Middleware(1, time.Minute) })
	assertPanics("zero rate", func() { rl.Middleware(0, time.Minute) })
	assertPanics("sub-ms window", func() { rl.Middleware(1, time.Microsecond) })
}
