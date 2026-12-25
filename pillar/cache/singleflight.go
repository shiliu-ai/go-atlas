package cache

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sync/singleflight"
)

// GetOrLoad returns the cached value for key, or coalesces concurrent misses
// for the same key via singleflight so only one goroutine executes loader and
// backfills Redis with ttl.
//
// Semantics:
//   - A cached empty string ("") counts as a cache hit (via GetFound), so
//     negative-caching does not re-trigger loader.
//   - If a caller's ctx is cancelled while waiting on a shared flight, that
//     caller returns ctx.Err() immediately without aborting the in-flight
//     loader for other concurrent waiters. Loader receives
//     context.WithoutCancel(ctx) (preserving trace/request values); bound
//     loader latency inside loader itself if needed.
//   - If loader returns an error, nothing is written to Redis and the error is
//     returned to waiters.
//   - Cache backfill is best-effort: if Set fails after loader succeeds, the
//     loaded value is still returned so a transient Redis write error does not
//     fail the read.
func (r *RedisCache) GetOrLoad(
	ctx context.Context,
	key string,
	ttl time.Duration,
	loader func(ctx context.Context) (string, error),
) (string, error) {
	if r == nil || r.client == nil {
		return "", errors.New("cache: redis client not initialized")
	}
	return getOrLoad(ctx, &r.sf, r.GetFound, r.Set, key, ttl, loader)
}

func getOrLoad(
	ctx context.Context,
	sf *singleflight.Group,
	getFound func(context.Context, string) (string, bool, error),
	set func(context.Context, string, string, time.Duration) error,
	key string,
	ttl time.Duration,
	loader func(context.Context) (string, error),
) (string, error) {
	if loader == nil {
		return "", errors.New("cache: nil loader")
	}

	if val, found, err := getFound(ctx, key); err != nil {
		return "", err
	} else if found {
		return val, nil
	}

	// Detach caller cancellation so one impatient client cannot cancel a shared
	// loader flight that other concurrent callers are waiting on, while keeping
	// trace/context values intact.
	flightCtx := context.WithoutCancel(ctx)

	ch := sf.DoChan(key, func() (any, error) {
		// Re-check cache in case a preceding flight just populated it before we
		// entered DoChan.
		if val, found, err := getFound(flightCtx, key); err == nil && found {
			return val, nil
		}

		val, err := loader(flightCtx)
		if err != nil {
			return "", err
		}
		_ = set(flightCtx, key, val, ttl)
		return val, nil
	})

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		val, _ := res.Val.(string)
		return val, nil
	}
}
