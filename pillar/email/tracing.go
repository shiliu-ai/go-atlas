package email

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/shiliu-ai/go-atlas/pillar/email"

type tracedEmail struct {
	inner  Email
	driver string
	name   string
}

func wrapTracing(name, driver string, inner Email) Email {
	if inner == nil {
		return nil
	}
	return &tracedEmail{
		inner:  inner,
		driver: driver,
		name:   name,
	}
}

func (t *tracedEmail) Send(ctx context.Context, req *SendRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := []attribute.KeyValue{
		attribute.String("email.driver", t.driver),
		attribute.String("email.instance", t.name),
	}
	if req != nil {
		mode := "direct"
		if req.TemplateID != "" {
			mode = "template"
		}
		attrs = append(attrs,
			attribute.String("email.mode", mode),
			attribute.Int("email.recipient_count", len(req.To)+len(req.Cc)+len(req.Bcc)),
		)
	}
	ctx, span := otel.Tracer(tracerName).Start(ctx, "email.Send",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	defer span.End()
	err := t.inner.Send(ctx, req)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

func (t *tracedEmail) Ping(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, span := otel.Tracer(tracerName).Start(ctx, "email.Ping",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("email.driver", t.driver),
			attribute.String("email.instance", t.name),
		),
	)
	defer span.End()
	err := t.inner.Ping(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}
