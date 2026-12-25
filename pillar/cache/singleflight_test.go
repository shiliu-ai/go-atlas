package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"
)

type memStore struct {
	mu      sync.Mutex
	data    map[string]string
	getErr  error
	setErr  error
	setHits atomic.Int32
}

func newMemStore() *memStore {
	return &memStore{data: make(map[string]string)}
}

func (m *memStore) getFound(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return "", false, m.getErr
	}
	v, ok := m.data[key]
	return v, ok, nil
}

func (m *memStore) set(_ context.Context, key, val string, _ time.Duration) error {
	m.setHits.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setErr != nil {
		return m.setErr
	}
	m.data[key] = val
	return nil
}

func TestGetOrLoad_CoalescesConcurrentMisses(t *testing.T) {
	store := newMemStore()
	var sf singleflight.Group
	var loads atomic.Int32
	gate := make(chan struct{})

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	results := make([]string, workers)
	errs := make([]error, workers)

	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = getOrLoad(
				context.Background(),
				&sf,
				store.getFound,
				store.set,
				"hot-key",
				time.Minute,
				func(ctx context.Context) (string, error) {
					loads.Add(1)
					<-gate
					return "computed-value", nil
				},
			)
		}(i)
	}

	// Wait briefly until at least one worker enters the loader, then release.
	deadline := time.Now().Add(time.Second)
	for loads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(gate)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("loader invocations = %d, want 1", got)
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if results[i] != "computed-value" {
			t.Fatalf("worker %d result = %q, want %q", i, results[i], "computed-value")
		}
	}

	// Subsequent call hits cache directly without invoking loader.
	val, err := getOrLoad(context.Background(), &sf, store.getFound, store.set, "hot-key", time.Minute,
		func(ctx context.Context) (string, error) {
			loads.Add(1)
			return "stale", nil
		})
	if err != nil || val != "computed-value" {
		t.Fatalf("cached hit = (%q, %v), want (computed-value, nil)", val, err)
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loader invocations after cache hit = %d, want 1", got)
	}
}

func TestGetOrLoad_NegativeCacheEmptyString(t *testing.T) {
	store := newMemStore()
	store.data["empty-key"] = ""
	var sf singleflight.Group
	var loads atomic.Int32

	val, err := getOrLoad(context.Background(), &sf, store.getFound, store.set, "empty-key", time.Minute,
		func(ctx context.Context) (string, error) {
			loads.Add(1)
			return "should-not-run", nil
		})
	if err != nil || val != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil)", val, err)
	}
	if loads.Load() != 0 {
		t.Fatalf("loader ran %d times on cached empty string, want 0", loads.Load())
	}
}

func TestGetOrLoad_CallerCancelDoesNotAbortPeers(t *testing.T) {
	store := newMemStore()
	var sf singleflight.Group
	entered := make(chan struct{})
	release := make(chan struct{})

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	var errCancelled, errPeer error
	var valPeer string

	go func() {
		defer wg.Done()
		_, errCancelled = getOrLoad(cancelCtx, &sf, store.getFound, store.set, "shared", time.Minute,
			func(ctx context.Context) (string, error) {
				close(entered)
				<-release
				// Loader ctx must still be alive despite first caller cancelling.
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return "peer-ok", nil
			})
	}()

	<-entered

	go func() {
		defer wg.Done()
		valPeer, errPeer = getOrLoad(context.Background(), &sf, store.getFound, store.set, "shared", time.Minute,
			func(ctx context.Context) (string, error) {
				return "unexpected-second-loader", nil
			})
	}()

	// Give peer goroutine time to join the singleflight group, then cancel caller 1.
	time.Sleep(20 * time.Millisecond)
	cancel()
	// Release loader so peer completes.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(errCancelled, context.Canceled) {
		t.Fatalf("cancelled caller err = %v, want context.Canceled", errCancelled)
	}
	if errPeer != nil || valPeer != "peer-ok" {
		t.Fatalf("peer got (%q, %v), want (peer-ok, nil)", valPeer, errPeer)
	}
}

func TestGetOrLoad_LoaderErrorNotCachedAndSetFailureBestEffort(t *testing.T) {
	store := newMemStore()
	var sf singleflight.Group

	wantErr := errors.New("db down")
	if _, err := getOrLoad(context.Background(), &sf, store.getFound, store.set, "err-key", time.Minute,
		func(ctx context.Context) (string, error) {
			return "", wantErr
		}); !errors.Is(err, wantErr) {
		t.Fatalf("got err %v, want %v", err, wantErr)
	}
	if store.setHits.Load() != 0 {
		t.Fatalf("Set should not be called on loader error, got %d calls", store.setHits.Load())
	}

	// Best-effort backfill: Set error does not fail read.
	store.setErr = errors.New("redis readonly")
	val, err := getOrLoad(context.Background(), &sf, store.getFound, store.set, "set-fail-key", time.Minute,
		func(ctx context.Context) (string, error) {
			return "fresh", nil
		})
	if err != nil || val != "fresh" {
		t.Fatalf("got (%q, %v), want (fresh, nil)", val, err)
	}
}

func TestRedisCache_GetOrLoad_NilGuards(t *testing.T) {
	var nilCache *RedisCache
	if _, err := nilCache.GetOrLoad(context.Background(), "k", time.Minute, func(context.Context) (string, error) {
		return "v", nil
	}); err == nil {
		t.Fatal("expected error on nil RedisCache")
	}

	var sf singleflight.Group
	store := newMemStore()
	if _, err := getOrLoad(context.Background(), &sf, store.getFound, store.set, "k", time.Minute, nil); err == nil {
		t.Fatal("expected error on nil loader")
	}
}
