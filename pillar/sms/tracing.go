package sms

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/shiliu-ai/go-atlas/pillar/sms"

type tracedSMS struct {
	inner  SMS
	driver string
	name   string
}

func wrapTracing(name, driver string, inner SMS) SMS {
	if inner == nil {
		return nil
	}
	return &tracedSMS{
		inner:  inner,
		driver: driver,
		name:   name,
	}
}

func (t *tracedSMS) Send(ctx context.Context, req *SendRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := []attribute.KeyValue{
		attribute.String("sms.driver", t.driver),
		attribute.String("sms.instance", t.name),
	}
	if req != nil && req.TemplateID != "" {
		attrs = append(attrs, attribute.String("sms.template_id", req.TemplateID))
	}
	ctx, span := otel.Tracer(tracerName).Start(ctx, "sms.Send",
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

func (t *tracedSMS) Ping(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, span := otel.Tracer(tracerName).Start(ctx, "sms.Ping",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("sms.driver", t.driver),
			attribute.String("sms.instance", t.name),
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
