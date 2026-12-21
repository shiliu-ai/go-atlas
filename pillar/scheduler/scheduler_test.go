package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// fakeLock is a test Locker recording calls.
type fakeLock struct {
	acquire    bool
	acquireErr error
	acquired   int
	released   int
}

func (f *fakeLock) Acquire(context.Context) (bool, error) {
	f.acquired++
	return f.acquire, f.acquireErr
}

func (f *fakeLock) Release(context.Context) error {
	f.released++
	return nil
}

func testManager() *Manager {
	return &Manager{cron: cron.New(), logger: log.NewDefault(log.LevelError)}
}

func TestManager_Register_Validation(t *testing.T) {
	m := testManager()
	noop := func(context.Context) error { return nil }

	if err := m.Register(Job{Spec: "@every 1m", Run: noop}); err == nil {
		t.Error("expected error for missing Name")
	}
	if err := m.Register(Job{Name: "x", Run: noop}); err == nil {
		t.Error("expected error for missing Spec")
	}
	if err := m.Register(Job{Name: "x", Spec: "@every 1m"}); err == nil {
		t.Error("expected error for missing Run")
	}
	if err := m.Register(Job{Name: "x", Spec: "not-a-cron", Run: noop}); err == nil {
		t.Error("expected error for invalid spec")
	}
	if err := m.Register(Job{Name: "ok", Spec: "@every 1m", Run: noop}); err != nil {
		t.Errorf("valid job: %v", err)
	}
}

func TestManager_RunJob_LockGatesExecution(t *testing.T) {
	cases := []struct {
		name        string
		lock        *fakeLock
		wantRuns    int
		wantRelease int
	}{
		{"no lock runs", nil, 1, 0},
		{"lock granted runs and releases", &fakeLock{acquire: true}, 1, 1},
		{"lock denied skips", &fakeLock{acquire: false}, 0, 0},
		{"lock error skips", &fakeLock{acquireErr: errors.New("boom")}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs := 0
			job := Job{Name: "t", Spec: "@every 1h", Run: func(context.Context) error { runs++; return nil }}
			if tc.lock != nil {
				job.Lock = tc.lock
			}

			testManager().runJob(job)

			if runs != tc.wantRuns {
				t.Errorf("runs = %d, want %d", runs, tc.wantRuns)
			}
			if tc.lock != nil && tc.lock.released != tc.wantRelease {
				t.Errorf("released = %d, want %d", tc.lock.released, tc.wantRelease)
			}
		})
	}
}

func TestManager_RunJob_RecoversPanic(t *testing.T) {
	job := Job{Name: "panicky", Spec: "@every 1h", Run: func(context.Context) error { panic("boom") }}
	// Must not panic.
	testManager().runJob(job)
}

// TestManager_Register_SkipsOverlappingRuns verifies that when a job runs longer
// than its interval, the next fire is skipped rather than started concurrently.
// robfig/cron rounds @every intervals up to a 1s minimum, so the blocked run
// must span more than one such interval.
func TestManager_Register_SkipsOverlappingRuns(t *testing.T) {
	m := testManager()
	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32
	var starts atomic.Int32

	release := make(chan struct{})
	err := m.Register(Job{Name: "slow", Spec: "@every 1s", Run: func(context.Context) error {
		starts.Add(1)
		n := concurrent.Add(1)
		for {
			old := maxConcurrent.Load()
			if n <= old || maxConcurrent.CompareAndSwap(old, n) {
				break
			}
		}
		<-release // block so later fires arrive while this run is in flight
		concurrent.Add(-1)
		return nil
	}})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Span several 1s fires while the first run is blocked.
	time.Sleep(2500 * time.Millisecond)
	if got := maxConcurrent.Load(); got > 1 {
		t.Fatalf("job ran concurrently (max=%d); overlap guard failed", got)
	}
	close(release)
	_ = m.Stop(context.Background())

	if starts.Load() == 0 {
		t.Fatal("job never started")
	}
}

func TestManager_StartStop_RunsJob(t *testing.T) {
	m := testManager()
	done := make(chan struct{}, 1)
	err := m.Register(Job{Name: "tick", Spec: "@every 100ms", Run: func(context.Context) error {
		select {
		case done <- struct{}{}:
		default:
		}
		return nil
	}})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = m.Stop(context.Background()) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not run within 2s")
	}
}

func TestManager_RunJob_UsesCancellableContext(t *testing.T) {
	m := testManager()
	m.ctx, m.cancel = context.WithCancel(context.Background())

	started := make(chan struct{})
	done := make(chan struct{})
	job := Job{Name: "long", Spec: "@every 1h", Run: func(ctx context.Context) error {
		close(started)
		<-ctx.Done() // block until the manager context is cancelled
		return ctx.Err()
	}}

	go func() {
		m.runJob(job)
		close(done)
	}()

	<-started
	m.cancel() // simulate Stop signalling in-flight jobs

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runJob did not observe context cancellation")
	}
}

func TestManager_Stop_CancelsContext(t *testing.T) {
	m := testManager()
	m.ctx, m.cancel = context.WithCancel(context.Background())

	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if m.ctx.Err() == nil {
		t.Error("Stop did not cancel the manager context")
	}
}

func newTestReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	t.Cleanup(func() { otel.SetMeterProvider(prev) })
	return reader
}

func sumCounter(t *testing.T, reader *sdkmetric.ManualReader, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func TestScheduler_Metrics(t *testing.T) {
	reader := newTestReader(t)
	m := testManager() // existing helper: &Manager{cron, logger}

	m.runJob(Job{Name: "ok", Spec: "@every 1h", Run: func(context.Context) error { return nil }})
	m.runJob(Job{Name: "boom", Spec: "@every 1h", Run: func(context.Context) error { return errors.New("x") }})

	if got := sumCounter(t, reader, "scheduler.job.runs"); got != 2 {
		t.Fatalf("scheduler.job.runs = %d, want 2", got)
	}
}

func TestScheduler_RootSpanAndPanicTrace(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	m := testManager()
	var sawTraceID bool
	m.runJob(Job{
		Name: "daily-sync",
		Spec: "@every 1h",
		Run: func(ctx context.Context) error {
			sawTraceID = trace.SpanFromContext(ctx).SpanContext().HasTraceID()
			return nil
		},
	})
	if !sawTraceID {
		t.Fatal("expected job.Run ctx to carry an active trace span")
	}

	m.runJob(Job{
		Name: "panicky",
		Spec: "@every 1h",
		Run: func(context.Context) error {
			panic("unexpected nil")
		},
	})

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	if spans[0].Name != "scheduler.job daily-sync" || spans[0].SpanKind != trace.SpanKindInternal {
		t.Fatalf("unexpected success span: name=%q kind=%v", spans[0].Name, spans[0].SpanKind)
	}
	if spans[1].Name != "scheduler.job panicky" || spans[1].Status.Code != codes.Error {
		t.Fatalf("expected panicked job span to have Error status, got name=%q status=%v", spans[1].Name, spans[1].Status)
	}
}

type contextCheckLock struct {
	acquire        bool
	released       int
	releaseCtxErr  error
	releaseTraceID bool
}

func (l *contextCheckLock) Acquire(context.Context) (bool, error) {
	return l.acquire, nil
}

func (l *contextCheckLock) Release(ctx context.Context) error {
	l.released++
	l.releaseCtxErr = ctx.Err()
	l.releaseTraceID = trace.SpanFromContext(ctx).SpanContext().HasTraceID()
	return nil
}

func TestManager_Register_RejectsNegativeTimeout(t *testing.T) {
	m := testManager()
	err := m.Register(Job{
		Name:    "bad-timeout",
		Spec:    "@every 1m",
		Timeout: -time.Second,
		Run:     func(context.Context) error { return nil },
	})
	if err == nil {
		t.Fatal("expected error for negative Timeout")
	}
}

func TestManager_RunJob_TimeoutCancelsJobButStillReleasesLock(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	lock := &contextCheckLock{acquire: true}
	var runErr error
	m := testManager()
	m.runJob(Job{
		Name:    "slow-job",
		Spec:    "@every 1h",
		Timeout: 30 * time.Millisecond,
		Lock:    lock,
		Run: func(ctx context.Context) error {
			<-ctx.Done()
			runErr = ctx.Err()
			return runErr
		},
	})

	if !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", runErr)
	}
	if lock.released != 1 {
		t.Fatalf("lock released = %d, want 1", lock.released)
	}
	if lock.releaseCtxErr != nil {
		t.Fatalf("lock Release received cancelled ctx (%v); must use WithoutCancel", lock.releaseCtxErr)
	}
	if !lock.releaseTraceID {
		t.Fatal("lock Release ctx should preserve trace ID for observability")
	}
}

func TestScheduler_MetricsCarryJobNameAndDurationExcludesSkipped(t *testing.T) {
	reader := newTestReader(t)
	m := testManager()

	m.runJob(Job{Name: "billing", Spec: "@every 1h", Run: func(context.Context) error { return nil }})
	m.runJob(Job{Name: "skipped-job", Spec: "@every 1h", Lock: &fakeLock{acquire: false}, Run: func(context.Context) error { return nil }})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}

	var sawBillingRun, sawSkippedRun bool
	var durationCount uint64
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			switch met.Name {
			case "scheduler.job.runs":
				sum := met.Data.(metricdata.Sum[int64])
				for _, dp := range sum.DataPoints {
					jobAttr, _ := dp.Attributes.Value("scheduler.job.name")
					resAttr, _ := dp.Attributes.Value("result")
					if jobAttr.AsString() == "billing" && resAttr.AsString() == "success" && dp.Value == 1 {
						sawBillingRun = true
					}
					if jobAttr.AsString() == "skipped-job" && resAttr.AsString() == "skipped" && dp.Value == 1 {
						sawSkippedRun = true
					}
				}
			case "scheduler.job.duration":
				hist := met.Data.(metricdata.Histogram[float64])
				for _, dp := range hist.DataPoints {
					jobAttr, _ := dp.Attributes.Value("scheduler.job.name")
					if jobAttr.AsString() == "skipped-job" {
						t.Fatal("skipped job must not be recorded in scheduler.job.duration histogram")
					}
					durationCount += dp.Count
				}
			}
		}
	}
	if !sawBillingRun || !sawSkippedRun {
		t.Fatalf("missing expected job-labeled counter points: billing=%v skipped=%v", sawBillingRun, sawSkippedRun)
	}
	if durationCount != 1 {
		t.Fatalf("scheduler.job.duration count = %d, want 1", durationCount)
	}
}
