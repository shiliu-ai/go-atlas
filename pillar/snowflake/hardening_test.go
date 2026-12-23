package snowflake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/artifact/id"
)

type lostLeaseAllocator struct {
	acquireErr error
	reacquired atomic.Int32
	released   atomic.Int32
}

func (a *lostLeaseAllocator) Acquire(context.Context) (int64, error) {
	if a.acquireErr != nil {
		return 0, a.acquireErr
	}
	a.reacquired.Add(1)
	return 2, nil
}
func (a *lostLeaseAllocator) Renew(context.Context) (bool, error) { return false, nil }
func (a *lostLeaseAllocator) Release(context.Context) error {
	a.released.Add(1)
	return nil
}
func (a *lostLeaseAllocator) Close() error { return nil }

func TestTryRenew_ConfirmedLeaseLossClosesGateImmediately(t *testing.T) {
	sf, err := id.NewSnowflake(1)
	if err != nil {
		t.Fatal(err)
	}
	alloc := &lostLeaseAllocator{acquireErr: context.DeadlineExceeded}
	m := &Manager{
		logger:    log.NewDefault(log.LevelError),
		allocator: alloc,
		gen:       &Generator{},
		failSafe:  true,
		ttl:       30 * time.Second,
		renew:     50 * time.Millisecond,
		safety:    5 * time.Second,
	}
	m.gen.setSnowflake(sf)
	m.gen.setOpen(true)
	// Local lease estimate is still far in the future so only immediate
	// gate-closing on Renew()==false can protect uniqueness.
	m.setLease(time.Now().Add(25 * time.Second))

	m.tryRenew(context.Background())

	if _, err := m.Generate(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected gate closed (ErrUnavailable) after confirmed lease loss, got %v", err)
	}
}

func TestConfig_ValidateFailMode(t *testing.T) {
	for _, valid := range []string{"", "safe", "failsafe", "besteffort"} {
		cfg := Config{FailMode: valid}.withDefaults()
		if err := cfg.validate(true); err != nil {
			t.Errorf("valid fail_mode %q failed: %v", valid, err)
		}
	}
	cfg := Config{FailMode: "best_effort"}.withDefaults()
	if err := cfg.validate(true); err == nil {
		t.Fatal("expected error for typo fail_mode \"best_effort\"")
	}
}

func TestManager_StartStopConcurrentNoRace(t *testing.T) {
	sf, _ := id.NewSnowflake(1)
	m := &Manager{
		logger:    log.NewDefault(log.LevelError),
		allocator: &lostLeaseAllocator{},
		gen:       &Generator{},
		failSafe:  true,
		ttl:       30 * time.Second,
		renew:     10 * time.Second,
		safety:    5 * time.Second,
	}
	m.gen.setSnowflake(sf)
	m.gen.setOpen(true)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = m.Start(context.Background())
	}()
	go func() {
		defer wg.Done()
		_ = m.Stop(context.Background())
	}()
	wg.Wait()
	// Second Stop must be a safe no-op.
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}
