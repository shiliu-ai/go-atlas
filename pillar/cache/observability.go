package cache

import (
	"context"
	"errors"
	"net"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const otelScope = "github.com/shiliu-ai/go-atlas/pillar/cache"

// otelHook instruments go-redis commands and pipelines with lightweight
// OpenTelemetry client spans without recording command arguments/values
// (which may contain tokens, passwords, or PII).
type otelHook struct {
	serverAddr string
	db         int
}

func newOtelHook(addr string, db int) *otelHook {
	return &otelHook{
		serverAddr: serverAddress(addr),
		db:         db,
	}
}

func serverAddress(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	return addr
}

func (h *otelHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *otelHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		tracer := otel.Tracer(otelScope)
		op := cmd.Name()
		ctx, span := tracer.Start(ctx, "redis."+op,
			trace.WithSpanKind(trace.SpanKindClient),
		)
		defer span.End()

		attrs := []attribute.KeyValue{
			attribute.String("db.system", "redis"),
			attribute.String("db.operation", op),
			attribute.Int("db.redis.database_index", h.db),
		}
		if h.serverAddr != "" {
			attrs = append(attrs, attribute.String("server.address", h.serverAddr))
		}
		span.SetAttributes(attrs...)

		err := next(ctx, cmd)
		if errors.Is(err, redis.Nil) {
			span.SetAttributes(attribute.Bool("cache.hit", false))
			return err
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		return err
	}
}

func (h *otelHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		tracer := otel.Tracer(otelScope)
		ctx, span := tracer.Start(ctx, "redis.pipeline",
			trace.WithSpanKind(trace.SpanKindClient),
		)
		defer span.End()

		attrs := []attribute.KeyValue{
			attribute.String("db.system", "redis"),
			attribute.String("db.operation", "pipeline"),
			attribute.Int("db.redis.database_index", h.db),
			attribute.Int("db.redis.pipeline_length", len(cmds)),
		}
		if h.serverAddr != "" {
			attrs = append(attrs, attribute.String("server.address", h.serverAddr))
		}
		span.SetAttributes(attrs...)

		err := next(ctx, cmds)
		spanErr := firstPipelineError(err, cmds)
		if spanErr != nil {
			span.RecordError(spanErr)
			span.SetStatus(codes.Error, spanErr.Error())
		}
		return err
	}
}

// firstPipelineError returns the first non-redis.Nil error from a pipeline
// execution. go-redis returns the first command error overall, so a leading
// redis.Nil (normal cache miss) can mask a real failure on a later command.
func firstPipelineError(err error, cmds []redis.Cmder) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, redis.Nil) {
		return err
	}
	for _, cmd := range cmds {
		if cmdErr := cmd.Err(); cmdErr != nil && !errors.Is(cmdErr, redis.Nil) {
			return cmdErr
		}
	}
	return nil
}

var _ redis.Hook = (*otelHook)(nil)

// registerPoolMetrics registers a single OTel observable callback reporting
// go-redis connection pool statistics. The caller must Unregister the returned
// registration on Stop.
func registerPoolMetrics(client *redis.Client, addr string, db int) metric.Registration {
	if client == nil {
		return nil
	}
	meter := otel.Meter(otelScope)
	usage, err := meter.Int64ObservableUpDownCounter(
		"redis.client.connections.usage",
		metric.WithDescription("Number of Redis connections currently in use or idle"),
	)
	if err != nil {
		return nil
	}
	stale, err := meter.Int64ObservableCounter(
		"redis.client.connections.stale",
		metric.WithDescription("Total number of stale Redis connections removed from the pool"),
	)
	if err != nil {
		return nil
	}
	hits, err := meter.Int64ObservableCounter(
		"redis.client.pool.hits",
		metric.WithDescription("Total number of times a free Redis connection was found in the pool"),
	)
	if err != nil {
		return nil
	}
	misses, err := meter.Int64ObservableCounter(
		"redis.client.pool.misses",
		metric.WithDescription("Total number of times a free Redis connection was not found in the pool"),
	)
	if err != nil {
		return nil
	}
	timeouts, err := meter.Int64ObservableCounter(
		"redis.client.pool.timeouts",
		metric.WithDescription("Total number of times a wait timeout occurred acquiring a Redis connection"),
	)
	if err != nil {
		return nil
	}

	baseAttrs := []attribute.KeyValue{
		attribute.Int("db.redis.database_index", db),
	}
	if host := serverAddress(addr); host != "" {
		baseAttrs = append(baseAttrs, attribute.String("server.address", host))
	}
	usedAttrs := append(append([]attribute.KeyValue{}, baseAttrs...), attribute.String("state", "used"))
	idleAttrs := append(append([]attribute.KeyValue{}, baseAttrs...), attribute.String("state", "idle"))

	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := client.PoolStats()
		if stats == nil {
			return nil
		}
		used := int64(stats.TotalConns) - int64(stats.IdleConns)
		if used < 0 {
			used = 0
		}
		o.ObserveInt64(usage, used, metric.WithAttributes(usedAttrs...))
		o.ObserveInt64(usage, int64(stats.IdleConns), metric.WithAttributes(idleAttrs...))
		o.ObserveInt64(stale, int64(stats.StaleConns), metric.WithAttributes(baseAttrs...))
		o.ObserveInt64(hits, int64(stats.Hits), metric.WithAttributes(baseAttrs...))
		o.ObserveInt64(misses, int64(stats.Misses), metric.WithAttributes(baseAttrs...))
		o.ObserveInt64(timeouts, int64(stats.Timeouts), metric.WithAttributes(baseAttrs...))
		return nil
	}, usage, stale, hits, misses, timeouts)
	if err != nil {
		return nil
	}
	return reg
}
