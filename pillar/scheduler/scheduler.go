package scheduler

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

const lockReleaseTimeout = 5 * time.Second

// Locker is the minimal distributed lock the scheduler needs. It is satisfied
// structurally by *cache.RedisLock, so the scheduler does not import the cache
// pillar — the caller injects a lock via Job.Lock.
type Locker interface {
	// Acquire attempts to take the lock, returning true if acquired.
	Acquire(ctx context.Context) (bool, error)
	// Release releases the lock held by this instance.
	Release(ctx context.Context) error
}

// Job is a scheduled task.
type Job struct {
	// Name identifies the job in logs, traces, and metrics.
	Name string
	// Spec is a cron expression ("0 */5 * * *") or descriptor ("@every 30s").
	Spec string
	// Timeout, if > 0, bounds each run via context.WithTimeout so a hung job
	// cannot leak goroutines or hold its distributed lock indefinitely.
	// Zero disables the per-run deadline (cancelled only on scheduler Stop).
	Timeout time.Duration
	// Lock, if non-nil, makes the job single-executor across instances: on each
	// fire it runs only if the lock is acquired. Nil runs on every instance.
	//
	// The lock's TTL MUST exceed the job's worst-case run time (or Job.Timeout).
	// The scheduler does not renew the lock mid-run, so a run that outlives the
	// TTL lets the lock expire and another instance may start the same job
	// concurrently. Size the TTL with headroom, and prefer idempotent jobs.
	Lock Locker
	// Run is the task body; a returned error is logged.
	Run func(ctx context.Context) error
}

type schedMetrics struct {
	once     sync.Once
	runs     metric.Int64Counter
	duration metric.Float64Histogram
}

func (m *Manager) ensureMetrics() {
	m.metrics.once.Do(func() {
		meter := otel.Meter("github.com/shiliu-ai/go-atlas/pillar/scheduler")
		m.metrics.runs, _ = meter.Int64Counter("scheduler.job.runs",
			metric.WithDescription("Scheduled job executions by job name and result (success|skipped|failed)"))
		m.metrics.duration, _ = meter.Float64Histogram("scheduler.job.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Scheduled job execution duration in seconds"))
	})
}

func (m *Manager) recordRun(ctx context.Context, jobName, result string, elapsed time.Duration, recordDuration bool) {
	m.ensureMetrics()
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := metric.WithAttributes(
		attribute.String("scheduler.job.name", jobName),
		attribute.String("result", result),
	)
	if m.metrics.runs != nil {
		m.metrics.runs.Add(ctx, 1, attrs)
	}
	if recordDuration && m.metrics.duration != nil {
		m.metrics.duration.Record(ctx, elapsed.Seconds(), attrs)
	}
}

// Manager is the scheduler Pillar.
type Manager struct {
	cron   *cron.Cron
	logger log.Logger

	// ctx is the base context handed to each job run; cancel is called on Stop
	// so in-flight jobs can observe shutdown. Set in Init.
	ctx    context.Context
	cancel context.CancelFunc

	metrics schedMetrics
}

// Register schedules a job. Call it after atlas.New() and before Run().
// Returns an error if the job is incomplete or the spec is invalid.
func (m *Manager) Register(job Job) error {
	if job.Name == "" || job.Spec == "" || job.Run == nil {
		return fmt.Errorf("scheduler: job requires Name, Spec, and Run")
	}
	if job.Timeout < 0 {
		return fmt.Errorf("scheduler: job %q timeout must be >= 0", job.Name)
	}
	// Guard against overlapping runs of the same job on this instance: if a run
	// is still in flight when the next fire arrives (a job slower than its
	// interval), skip it rather than starting a second concurrent goroutine.
	var running atomic.Bool
	fn := func() {
		if !running.CompareAndSwap(false, true) {
			m.logger.Warn(m.baseCtx(), "scheduler job still running; skipping overlapping fire",
				log.F("job", job.Name))
			m.recordRun(m.baseCtx(), job.Name, "skipped", 0, false)
			return
		}
		defer running.Store(false)
		m.runJob(job)
	}
	if _, err := m.cron.AddFunc(job.Spec, fn); err != nil {
		return fmt.Errorf("scheduler: register %q: %w", job.Name, err)
	}
	return nil
}

// baseCtx returns the job base context, falling back to Background before Init.
func (m *Manager) baseCtx() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

// runJob executes one occurrence inside a root OpenTelemetry span, applying
// the optional single-executor lock and per-run Timeout, and recovering from
// panics so one bad run cannot crash the scheduler.
func (m *Manager) runJob(job Job) {
	baseCtx := m.baseCtx()

	tracer := otel.Tracer("github.com/shiliu-ai/go-atlas/pillar/scheduler")
	ctx, span := tracer.Start(baseCtx, "scheduler.job "+job.Name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("scheduler.job.name", job.Name)),
	)
	defer span.End()

	if job.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, job.Timeout)
		defer cancel()
	}

	var (
		startedAt time.Time
		started   bool
	)

	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("scheduler job %q panicked: %v", job.Name, r)
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String("scheduler.job.result", "failed"))
			m.logger.Error(ctx, "scheduler job panicked",
				log.F("job", job.Name),
				log.F("error", r),
				log.F("stack", string(debug.Stack())),
			)
			var elapsed time.Duration
			if started {
				elapsed = time.Since(startedAt)
			}
			m.recordRun(ctx, job.Name, "failed", elapsed, started)
		}
	}()

	if job.Lock != nil {
		acquired, err := job.Lock.Acquire(ctx)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String("scheduler.job.result", "skipped"))
			m.logger.Error(ctx, "scheduler job lock error",
				log.F("job", job.Name), log.F("error", err))
			m.recordRun(ctx, job.Name, "skipped", 0, false)
			return
		}
		if !acquired {
			span.SetAttributes(attribute.String("scheduler.job.result", "skipped"))
			m.logger.Debug(ctx, "scheduler job skipped: lock held elsewhere",
				log.F("job", job.Name))
			m.recordRun(ctx, job.Name, "skipped", 0, false)
			return
		}
		defer func() {
			// Detach cancellation from job timeout / shutdown so a timed-out
			// run can still release its distributed lock cleanly while keeping
			// the trace context for observability.
			relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
			defer relCancel()
			if err := job.Lock.Release(relCtx); err != nil {
				m.logger.Warn(relCtx, "scheduler job lock release failed",
					log.F("job", job.Name), log.F("error", err))
			}
		}()
	}

	startedAt = time.Now()
	started = true
	if err := job.Run(ctx); err != nil {
		elapsed := time.Since(startedAt)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.String("scheduler.job.result", "failed"))
		m.logger.Error(ctx, "scheduler job failed",
			log.F("job", job.Name), log.F("error", err))
		m.recordRun(ctx, job.Name, "failed", elapsed, true)
		return
	}
	elapsed := time.Since(startedAt)
	span.SetAttributes(attribute.String("scheduler.job.result", "success"))
	m.recordRun(ctx, job.Name, "success", elapsed, true)
}
