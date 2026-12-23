package atlas

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

// maxPreShutdownDelay caps server.pre_shutdown_delay so a mis-set or hostile
// config value cannot hang termination until the orchestrator SIGKILLs.
const maxPreShutdownDelay = 2 * time.Minute

// run starts all Pillar Starters, the HTTP server, and waits for a
// termination signal before performing graceful shutdown.
func (a *Atlas) run(ctx context.Context) error {
	a.logger.Info(ctx, "atlas starting", log.F("name", a.name))

	// runCtx is passed to all Pillar Starters and cancelled as soon as shutdown
	// begins (on signal, listener failure, or component error) so background
	// loops stop promptly rather than lingering on context.Background().
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// Start Pillars that implement Starter and user OnStart hooks.
	errCh := make(chan error, len(a.registry.Pillars())+len(a.onStart)+1)
	var bgWG sync.WaitGroup
	for _, p := range a.registry.Pillars() {
		if s, ok := p.(Starter); ok {
			bgWG.Add(1)
			go func(s Starter, name string) {
				defer bgWG.Done()
				defer func() {
					if r := recover(); r != nil {
						a.logger.Error(runCtx, "pillar panic recovered",
							log.F("pillar", name),
							log.F("error", r),
							log.F("stack", string(debug.Stack())),
						)
						errCh <- fmt.Errorf("pillar %s panicked: %v", name, r)
					}
				}()
				a.logger.Info(runCtx, "pillar starting", log.F("pillar", name))
				if err := s.Start(runCtx); err != nil {
					// Ignore expected cancellation errors emitted while shutting down
					// so a cancelling parent ctx isn't misclassified as a component failure.
					if runCtx.Err() != nil && stderrors.Is(err, context.Canceled) {
						return
					}
					errCh <- err
				}
			}(s, p.Name())
		}
	}
	for i, hook := range a.onStart {
		bgWG.Add(1)
		go func(idx int, fn func(context.Context) error) {
			defer bgWG.Done()
			defer func() {
				if r := recover(); r != nil {
					a.logger.Error(runCtx, "onStart hook panic recovered",
						log.F("hook_index", idx),
						log.F("error", r),
						log.F("stack", string(debug.Stack())),
					)
					errCh <- fmt.Errorf("atlas: onStart hook %d panicked: %v", idx, r)
				}
			}()
			if err := fn(runCtx); err != nil {
				if runCtx.Err() != nil && stderrors.Is(err, context.Canceled) {
					return
				}
				errCh <- err
			}
		}(i, hook)
	}

	// Bind the listener in the foreground so readiness flips to ready only
	// after the socket is actually accepting connections.
	ln, err := a.srv.listen()
	if err != nil {
		a.logger.Error(ctx, "http server listen failed", log.F("error", err))
		runCancel()
		shutdownErr := a.shutdownWithWait(context.Background(), &bgWG)
		return stderrors.Join(err, shutdownErr)
	}

	// Serve requests in a goroutine.
	go func() {
		a.logger.Info(ctx, "http server starting",
			log.F("port", a.srv.cfg.Port),
		)
		if err := a.srv.serve(ln); err != nil {
			errCh <- err
		}
	}()

	// Listener is up and Starters launched: accept traffic.
	a.setReadiness(readinessReady)
	a.logger.Info(ctx, "atlas ready", a.startupSummaryFields(ln.Addr().String())...)

	// Wait for the first termination signal (or a component error / cancelled ctx).
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	var runErr error
	select {
	case sig := <-quit:
		a.logger.Info(ctx, "received signal", log.F("signal", sig.String()))
	case err := <-errCh:
		a.logger.Error(ctx, "component error", log.F("error", err))
		runErr = err
	case <-ctx.Done():
		a.logger.Info(ctx, "context cancelled")
	}
	signal.Stop(quit)
	runCancel()

	// During shutdown a second signal must abort the drain delay and force a
	// faster stop — operators expect a second Ctrl-C / SIGTERM to cut the wait
	// short rather than block until the orchestrator SIGKILLs. Derive the
	// shutdown context from the next signal so the drain select and the server
	// shutdown timeout both observe it.
	shutdownCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdownErr := a.shutdownWithWait(shutdownCtx, &bgWG)
	return stderrors.Join(runErr, shutdownErr)
}

// shutdown performs graceful shutdown: mark the instance draining (so load
// balancers stop routing to it), stop the HTTP server, run OnStop hooks, then
// stop Pillars in reverse registration order, then clean up internal resources.
func (a *Atlas) shutdown(ctx context.Context) error {
	return a.shutdownWithWait(ctx, nil)
}

func (a *Atlas) shutdownWithWait(ctx context.Context, bgWG *sync.WaitGroup) error {
	a.logger.Info(ctx, "atlas shutting down", log.F("name", a.name))
	var shutdownErrs []error

	// Refuse new traffic first so load balancers drain this instance via
	// /readyz before the server stops.
	a.setReadiness(readinessDraining)

	// Give load balancers time to observe the draining state and stop routing
	// new traffic before we stop accepting. Endpoint removal propagates
	// asynchronously in Kubernetes, so this closes the black-hole window.
	if d := a.srv.cfg.PreShutdownDelay; d > 0 {
		if d > maxPreShutdownDelay {
			a.logger.Warn(ctx, "pre_shutdown_delay exceeds cap; clamping",
				log.F("configured", d.String()), log.F("cap", maxPreShutdownDelay.String()))
			d = maxPreShutdownDelay
		}
		a.logger.Info(ctx, "pre-shutdown drain delay", log.F("delay", d.String()))
		drainTimer := time.NewTimer(d)
		select {
		case <-drainTimer.C:
		case <-ctx.Done():
		}
		drainTimer.Stop()
	}

	// Stop HTTP server first.
	if err := a.srv.shutdown(ctx); err != nil {
		a.logger.Error(ctx, "server shutdown error", log.F("error", err))
		shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: server shutdown: %w", err))
	}

	// Bound the remaining cleanup phase (waiting for Starter/OnStart goroutines,
	// running OnStop hooks, and stopping Pillars) so a wedged hook or exporter
	// cannot stall shutdown indefinitely.
	cleanupTimeout := a.srv.cfg.ShutdownTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = 10 * time.Second
	}
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cleanupCancel()

	// Wait for Pillar Starters and OnStart background hooks to exit cleanly
	// before stopping infrastructure Pillars (DB, Redis, etc.) they may use.
	if bgWG != nil {
		done := make(chan struct{})
		go func() {
			bgWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-cleanupCtx.Done():
			a.logger.Warn(ctx, "background starters/hooks did not exit before shutdown timeout; continuing shutdown")
		}
	}

	// Run user OnStop hooks in reverse order while infrastructure Pillars
	// (database, cache, etc.) are still open.
	for i := len(a.onStop) - 1; i >= 0; i-- {
		fn := a.onStop[i]
		func(idx int) {
			defer func() {
				if r := recover(); r != nil {
					a.logger.Error(cleanupCtx, "onStop hook panic recovered",
						log.F("hook_index", idx),
						log.F("error", r),
						log.F("stack", string(debug.Stack())),
					)
					shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: onStop hook %d panicked: %v", idx, r))
				}
			}()
			if err := fn(cleanupCtx); err != nil {
				a.logger.Error(cleanupCtx, "onStop hook error",
					log.F("hook_index", idx),
					log.F("error", err),
				)
				shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: onStop hook %d: %w", idx, err))
			}
		}(i)
	}

	// Stop Pillars in reverse order, recovering panics so one failing Pillar
	// cannot skip cleanup of earlier infrastructure Pillars.
	pillars := a.registry.Pillars()
	for i := len(pillars) - 1; i >= 0; i-- {
		p := pillars[i]
		func(p Pillar) {
			defer func() {
				if r := recover(); r != nil {
					a.logger.Error(cleanupCtx, "pillar stop panic recovered",
						log.F("pillar", p.Name()),
						log.F("error", r),
						log.F("stack", string(debug.Stack())),
					)
					shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: stop pillar %q panicked: %v", p.Name(), r))
				}
			}()
			a.logger.Info(cleanupCtx, "stopping pillar", log.F("pillar", p.Name()))
			if err := p.Stop(cleanupCtx); err != nil {
				a.logger.Error(cleanupCtx, "pillar stop error",
					log.F("pillar", p.Name()),
					log.F("error", err),
				)
				shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: stop pillar %q: %w", p.Name(), err))
			}
		}(p)
	}

	// Stop rate limiter cleanup goroutine if active.
	if a.rateLimitStore != nil {
		a.rateLimitStore.stop()
	}

	// Close an injected rate limiter that owns resources (e.g. a Redis client).
	if closer, ok := a.rateLimiter.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			a.logger.Error(ctx, "rate limiter close error", log.F("error", err))
			shutdownErrs = append(shutdownErrs, fmt.Errorf("atlas: rate limiter close: %w", err))
		}
	}

	a.logger.Info(ctx, "atlas stopped", log.F("name", a.name))
	return stderrors.Join(shutdownErrs...)
}

// startupSummaryFields builds the structured fields logged once the HTTP
// listener is bound and the service transitions to ready.
func (a *Atlas) startupSummaryFields(addr string) []log.Field {
	pillars := a.registry.Pillars()
	pillarNames := make([]string, 0, len(pillars))
	for _, p := range pillars {
		pillarNames = append(pillarNames, p.Name())
	}

	fields := []log.Field{
		log.F("name", a.name),
		log.F("addr", addr),
		log.F("mode", a.srv.cfg.Mode),
		log.F("pillars", pillarNames),
	}
	if a.srv.cfg.MaxBodyBytes > 0 {
		fields = append(fields, log.F("max_body_bytes", a.srv.cfg.MaxBodyBytes))
	}
	if a.coreCfg.Health.ShowDetails {
		fields = append(fields, log.F("health_details", true))
	}
	return fields
}
