package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type stubStorage struct {
	err    error
	bucket string
}

func (s *stubStorage) Put(context.Context, string, io.Reader, int64, string) error { return s.err }
func (s *stubStorage) Get(context.Context, string) (io.ReadCloser, error) {
	if s.err != nil {
		return nil, s.err
	}
	return io.NopCloser(strings.NewReader("ok")), nil
}
func (s *stubStorage) Delete(context.Context, string) error              { return s.err }
func (s *stubStorage) Head(context.Context, string) (*ObjectInfo, error) { return &ObjectInfo{}, s.err }
func (s *stubStorage) Exists(context.Context, string) (bool, error)      { return s.err == nil, s.err }
func (s *stubStorage) List(context.Context, *ListInput) (*ListOutput, error) {
	return &ListOutput{}, s.err
}
func (s *stubStorage) Copy(context.Context, string, string) error { return s.err }
func (s *stubStorage) SignURL(context.Context, string, time.Duration) (string, error) {
	return "https://example.com/signed", s.err
}
func (s *stubStorage) SignPutURL(context.Context, string, string, time.Duration) (string, error) {
	return "https://example.com/put", s.err
}
func (s *stubStorage) WithBucket(bucket string) Storage {
	return &stubStorage{err: s.err, bucket: bucket}
}
func (s *stubStorage) Ping(context.Context) error { return s.err }

func TestTracedStorage_EmitsClientSpansWithoutLeakingKeys(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	s := wrapTracing("default", "s3", &stubStorage{})
	if err := s.Put(context.Background(), "users/alice-phone-13800138000/avatar.png", strings.NewReader("x"), 1, "image/png"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, err := s.WithBucket("other").Get(context.Background(), "secret/doc.pdf")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_ = rc.Close()

	failing := wrapTracing("backup", "cos", &stubStorage{err: errors.New("access denied")})
	if err := failing.Delete(context.Background(), "k"); err == nil {
		t.Fatal("expected error")
	}

	spans := exporter.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	if spans[0].Name != "storage.Put" || spans[0].SpanKind != trace.SpanKindClient {
		t.Fatalf("span[0] = name:%q kind:%v", spans[0].Name, spans[0].SpanKind)
	}
	if spans[1].Name != "storage.Get" || spans[1].SpanKind != trace.SpanKindClient {
		t.Fatalf("span[1] = name:%q kind:%v", spans[1].Name, spans[1].SpanKind)
	}
	if spans[2].Name != "storage.Delete" || spans[2].Status.Code != codes.Error {
		t.Fatalf("span[2] = name:%q status:%v", spans[2].Name, spans[2].Status)
	}
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			val := attr.Value.Emit()
			if strings.Contains(val, "13800138000") || strings.Contains(val, "secret/doc.pdf") {
				t.Fatalf("span %q leaked object key in attribute %s=%q", sp.Name, attr.Key, val)
			}
		}
	}
}
