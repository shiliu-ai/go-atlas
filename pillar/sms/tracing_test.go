package sms

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type stubSMS struct {
	err error
}

func (s *stubSMS) Send(context.Context, *SendRequest) error { return s.err }
func (s *stubSMS) Ping(context.Context) error               { return s.err }

func TestTracedSMS_EmitsClientSpanWithoutPII(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	svc := wrapTracing("default", "tencentcloud", &stubSMS{})
	err := svc.Send(context.Background(), &SendRequest{
		Phone:      "+8613800138000",
		TemplateID: "tpl-otp-1",
		Params:     []string{"998877", "5"},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	failing := wrapTracing("backup", "tencentcloud", &stubSMS{err: errors.New("provider timeout")})
	if err := failing.Send(context.Background(), &SendRequest{Phone: "+8613800138000"}); err == nil {
		t.Fatal("expected error")
	}

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	if spans[0].Name != "sms.Send" || spans[0].SpanKind != trace.SpanKindClient {
		t.Fatalf("span[0] = name:%q kind:%v", spans[0].Name, spans[0].SpanKind)
	}
	if spans[1].Status.Code != codes.Error {
		t.Fatalf("span[1] status = %v, want Error", spans[1].Status)
	}
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			val := attr.Value.Emit()
			if strings.Contains(val, "13800138000") || strings.Contains(val, "998877") {
				t.Fatalf("span %q leaked PII in attribute %s=%q", sp.Name, attr.Key, val)
			}
		}
	}
}
