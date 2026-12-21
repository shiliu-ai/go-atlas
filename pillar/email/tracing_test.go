package email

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

type stubEmail struct {
	err error
}

func (s *stubEmail) Send(context.Context, *SendRequest) error { return s.err }
func (s *stubEmail) Ping(context.Context) error               { return s.err }

func TestTracedEmail_EmitsClientSpanWithoutPII(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	svc := wrapTracing("default", "smtp", &stubEmail{})
	err := svc.Send(context.Background(), &SendRequest{
		To:      []string{"alice@example.com"},
		Cc:      []string{"bob@example.com"},
		Subject: "Your OTP is 654321",
		Body:    "<p>secret body</p>",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	failing := wrapTracing("ses", "tencentcloud", &stubEmail{err: errors.New("quota exceeded")})
	if err := failing.Send(context.Background(), &SendRequest{
		To:         []string{"alice@example.com"},
		TemplateID: "tpl-welcome",
	}); err == nil {
		t.Fatal("expected error")
	}

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	if spans[0].Name != "email.Send" || spans[0].SpanKind != trace.SpanKindClient {
		t.Fatalf("span[0] = name:%q kind:%v", spans[0].Name, spans[0].SpanKind)
	}
	if spans[1].Status.Code != codes.Error {
		t.Fatalf("span[1] status = %v, want Error", spans[1].Status)
	}
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			val := attr.Value.Emit()
			if strings.Contains(val, "alice@example.com") || strings.Contains(val, "654321") || strings.Contains(val, "secret body") {
				t.Fatalf("span %q leaked PII in attribute %s=%q", sp.Name, attr.Key, val)
			}
		}
	}
}
