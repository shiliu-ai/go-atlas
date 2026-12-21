package storage

import (
	"context"
	"io"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/shiliu-ai/go-atlas/pillar/storage"

type tracedStorage struct {
	inner  Storage
	driver string
	name   string
}

func wrapTracing(name, driver string, inner Storage) Storage {
	if inner == nil {
		return nil
	}
	return &tracedStorage{
		inner:  inner,
		driver: driver,
		name:   name,
	}
}

func (t *tracedStorage) start(ctx context.Context, op string) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return otel.Tracer(tracerName).Start(ctx, "storage."+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("storage.driver", t.driver),
			attribute.String("storage.instance", t.name),
			attribute.String("storage.operation", op),
		),
	)
}

func recordSpanErr(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
}

func (t *tracedStorage) Put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error {
	ctx, span := t.start(ctx, "Put")
	defer span.End()
	err := t.inner.Put(ctx, key, reader, size, contentType)
	recordSpanErr(span, err)
	return err
}

func (t *tracedStorage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	ctx, span := t.start(ctx, "Get")
	defer span.End()
	rc, err := t.inner.Get(ctx, key)
	recordSpanErr(span, err)
	return rc, err
}

func (t *tracedStorage) Delete(ctx context.Context, key string) error {
	ctx, span := t.start(ctx, "Delete")
	defer span.End()
	err := t.inner.Delete(ctx, key)
	recordSpanErr(span, err)
	return err
}

func (t *tracedStorage) Head(ctx context.Context, key string) (*ObjectInfo, error) {
	ctx, span := t.start(ctx, "Head")
	defer span.End()
	info, err := t.inner.Head(ctx, key)
	recordSpanErr(span, err)
	return info, err
}

func (t *tracedStorage) Exists(ctx context.Context, key string) (bool, error) {
	ctx, span := t.start(ctx, "Exists")
	defer span.End()
	ok, err := t.inner.Exists(ctx, key)
	recordSpanErr(span, err)
	return ok, err
}

func (t *tracedStorage) List(ctx context.Context, input *ListInput) (*ListOutput, error) {
	ctx, span := t.start(ctx, "List")
	defer span.End()
	out, err := t.inner.List(ctx, input)
	recordSpanErr(span, err)
	return out, err
}

func (t *tracedStorage) Copy(ctx context.Context, srcKey, dstKey string) error {
	ctx, span := t.start(ctx, "Copy")
	defer span.End()
	err := t.inner.Copy(ctx, srcKey, dstKey)
	recordSpanErr(span, err)
	return err
}

func (t *tracedStorage) SignURL(ctx context.Context, key string, expire time.Duration) (string, error) {
	ctx, span := t.start(ctx, "SignURL")
	defer span.End()
	u, err := t.inner.SignURL(ctx, key, expire)
	recordSpanErr(span, err)
	return u, err
}

func (t *tracedStorage) SignPutURL(ctx context.Context, key string, contentType string, expire time.Duration) (string, error) {
	ctx, span := t.start(ctx, "SignPutURL")
	defer span.End()
	u, err := t.inner.SignPutURL(ctx, key, contentType, expire)
	recordSpanErr(span, err)
	return u, err
}

func (t *tracedStorage) WithBucket(bucket string) Storage {
	return wrapTracing(t.name, t.driver, t.inner.WithBucket(bucket))
}

func (t *tracedStorage) Ping(ctx context.Context) error {
	ctx, span := t.start(ctx, "Ping")
	defer span.End()
	err := t.inner.Ping(ctx)
	recordSpanErr(span, err)
	return err
}
