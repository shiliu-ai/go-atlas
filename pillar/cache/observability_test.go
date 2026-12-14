package cache

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestOtelHook_ProcessAndPipeline(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	hook := newOtelHook("redis.example.com:6380", 2)

	t.Run("normal command omits sensitive arguments", func(t *testing.T) {
		exporter.Reset()
		cmd := redis.NewStatusCmd(context.Background(), "set", "session:tok_secret", "super-secret-payload")
		fn := hook.ProcessHook(func(ctx context.Context, c redis.Cmder) error {
			return nil
		})
		if err := fn(context.Background(), cmd); err != nil {
			t.Fatalf("ProcessHook: %v", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		sp := spans[0]
		if sp.SpanKind != trace.SpanKindClient || sp.Name != "redis.set" {
			t.Fatalf("unexpected span: kind=%v name=%q", sp.SpanKind, sp.Name)
		}
		attrs := make(map[string]string)
		for _, a := range sp.Attributes {
			val := a.Value.Emit()
			attrs[string(a.Key)] = val
			if strings.Contains(val, "super-secret-payload") || strings.Contains(val, "tok_secret") {
				t.Errorf("span attribute %s leaked command arg: %q", a.Key, val)
			}
		}
		if attrs["db.system"] != "redis" || attrs["db.operation"] != "set" || attrs["server.address"] != "redis.example.com" || attrs["db.redis.database_index"] != "2" {
			t.Errorf("unexpected attrs: %+v", attrs)
		}
	})

	t.Run("redis.Nil is recorded as cache miss, not span error", func(t *testing.T) {
		exporter.Reset()
		cmd := redis.NewStringCmd(context.Background(), "get", "missing:key")
		fn := hook.ProcessHook(func(ctx context.Context, c redis.Cmder) error {
			return redis.Nil
		})
		err := fn(context.Background(), cmd)
		if !errors.Is(err, redis.Nil) {
			t.Fatalf("err = %v, want redis.Nil", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code == codes.Error {
			t.Errorf("redis.Nil must not set span status to Error")
		}
		foundMiss := false
		for _, a := range spans[0].Attributes {
			if string(a.Key) == "cache.hit" && a.Value.Emit() == "false" {
				foundMiss = true
			}
		}
		if !foundMiss {
			t.Errorf("expected cache.hit=false attribute on redis.Nil span")
		}
	})

	t.Run("real error marks span as error", func(t *testing.T) {
		exporter.Reset()
		cmd := redis.NewStringCmd(context.Background(), "get", "k")
		fn := hook.ProcessHook(func(ctx context.Context, c redis.Cmder) error {
			return errors.New("connection reset")
		})
		if err := fn(context.Background(), cmd); err == nil {
			t.Fatal("expected error")
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code != codes.Error {
			t.Errorf("Status.Code = %v, want Error", spans[0].Status.Code)
		}
	})

	t.Run("pipeline emits pipeline span with length", func(t *testing.T) {
		exporter.Reset()
		cmds := []redis.Cmder{
			redis.NewStringCmd(context.Background(), "get", "a"),
			redis.NewStringCmd(context.Background(), "get", "b"),
		}
		fn := hook.ProcessPipelineHook(func(ctx context.Context, cs []redis.Cmder) error {
			return nil
		})
		if err := fn(context.Background(), cmds); err != nil {
			t.Fatalf("ProcessPipelineHook: %v", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		sp := spans[0]
		if sp.Name != "redis.pipeline" || sp.SpanKind != trace.SpanKindClient {
			t.Fatalf("unexpected pipeline span: name=%q kind=%v", sp.Name, sp.SpanKind)
		}
		foundLen := false
		for _, a := range sp.Attributes {
			if string(a.Key) == "db.redis.pipeline_length" && a.Value.Emit() == "2" {
				foundLen = true
			}
		}
		if !foundLen {
			t.Errorf("missing db.redis.pipeline_length=2 attribute")
		}
	})

	t.Run("pipeline records real error even when preceded by redis.Nil", func(t *testing.T) {
		exporter.Reset()
		cmdMiss := redis.NewStringCmd(context.Background(), "get", "missing")
		cmdFail := redis.NewStringCmd(context.Background(), "get", "broken")
		cmds := []redis.Cmder{cmdMiss, cmdFail}

		fn := hook.ProcessPipelineHook(func(ctx context.Context, cs []redis.Cmder) error {
			cmdMiss.SetErr(redis.Nil)
			cmdFail.SetErr(errors.New("READONLY replica"))
			// go-redis returns the first command's error (redis.Nil).
			return redis.Nil
		})
		if err := fn(context.Background(), cmds); !errors.Is(err, redis.Nil) {
			t.Fatalf("err = %v, want redis.Nil", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status.Code != codes.Error {
			t.Fatalf("Status.Code = %v, want Error (real error masked by redis.Nil)", spans[0].Status.Code)
		}
		if !strings.Contains(spans[0].Status.Description, "READONLY") {
			t.Fatalf("Status.Description = %q, want READONLY", spans[0].Status.Description)
		}
	})
}

func TestRegisterPoolMetrics_CollectAndStopUnregisters(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	defer func() {
		otel.SetMeterProvider(prev)
		_ = mp.Shutdown(context.Background())
	}()

	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	rc := &RedisCache{
		client:    client,
		metricReg: registerPoolMetrics(client, "redis.example.com:6379", 1),
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	gotNames := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			gotNames[m.Name] = true
		}
	}
	wantNames := []string{
		"redis.client.connections.usage",
		"redis.client.connections.stale",
		"redis.client.pool.hits",
		"redis.client.pool.misses",
		"redis.client.pool.timeouts",
	}
	for _, name := range wantNames {
		if !gotNames[name] {
			t.Errorf("missing metric %q (got %v)", name, gotNames)
		}
	}

	// Stop must unregister the callback cleanly.
	if err := rc.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if rc.metricReg != nil {
		t.Fatalf("expected metricReg to be cleared on Stop")
	}
}
