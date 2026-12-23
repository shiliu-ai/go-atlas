package atlas

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestLazyRegistry_SlowKeyDoesNotBlockOtherKeysOrSnapshot(t *testing.T) {
	blockSlow := make(chan struct{})
	slowEntered := make(chan struct{})

	reg := NewLazyRegistry("db", map[string]string{
		"fast": "fast-dsn",
		"slow": "slow-dsn",
	}, func(name, cfg string) (string, error) {
		if name == "slow" {
			close(slowEntered)
			<-blockSlow
		}
		return "conn:" + cfg, nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = reg.Get("slow")
	}()

	<-slowEntered

	// While "slow" is blocked in initFn, "fast" and Snapshot() must complete
	// immediately without waiting on "slow".
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, err := reg.Get("fast")
		if err != nil || got != "conn:fast-dsn" {
			t.Errorf("Get(fast) = %q, %v", got, err)
		}
		snap := reg.Snapshot()
		if snap["fast"] != "conn:fast-dsn" {
			t.Errorf("Snapshot missing fast: %v", snap)
		}
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		close(blockSlow)
		t.Fatal("Get(fast) / Snapshot() blocked behind slow key initialization")
	}

	close(blockSlow)
	wg.Wait()
}

func TestNewE_InvalidServerModeReturnsErrorWithoutPanic(t *testing.T) {
	dir := writeTempConfig(t, "server:\n  mode: prod\n")
	if _, err := NewE("bad-mode", WithConfigPaths(dir)); err == nil {
		t.Fatal("expected error for invalid server.mode")
	}
}

func TestMemStore_BoundedBucketsPreventOOM(t *testing.T) {
	oldCap := maxMemRateLimitBuckets
	maxMemRateLimitBuckets = 2
	defer func() { maxMemRateLimitBuckets = oldCap }()

	s := &memStore{
		buckets: make(map[string]*rlBucket),
		rate:    5,
		window:  time.Minute,
		done:    make(chan struct{}),
	}
	if ok, _ := s.Allow(context.Background(), "ip-1"); !ok {
		t.Fatal("ip-1 should be allowed")
	}
	if ok, _ := s.Allow(context.Background(), "ip-2"); !ok {
		t.Fatal("ip-2 should be allowed")
	}
	// 3rd distinct IP while map is at capacity must be rejected without growing map.
	if ok, _ := s.Allow(context.Background(), "ip-3"); ok {
		t.Fatal("ip-3 should be rejected when bucket cap is saturated")
	}
	if len(s.buckets) > 2 {
		t.Fatalf("buckets grew beyond cap: %d", len(s.buckets))
	}
}

func TestDisableWriteDeadline_MiddlewareRunsSafely(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/stream", DisableWriteDeadline(), func(c *gin.Context) {
		c.String(http.StatusOK, "streamed")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if w.Code != http.StatusOK || w.Body.String() != "streamed" {
		t.Fatalf("got status=%d body=%q", w.Code, w.Body.String())
	}
}
