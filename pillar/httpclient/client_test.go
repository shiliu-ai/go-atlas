package httpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// dropConnServer 返回一个 httptest.Server：每次请求先计数，然后 hijack 底层
// 连接并直接关闭（不写任何响应），令客户端的 http.Client.Do 返回连接级错误。
// 这样可确定性地触发 Do() 重试循环里的 `err != nil` 分支。
func dropConnServer(t *testing.T, hits *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("responsewriter does not support hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close() // 不响应直接断开 -> 客户端看到传输层错误
	}))
}

// TestDo_ConnectionError_RetryGatedByMethod 锁定 A1 行为：连接级错误只对幂等
// 方法重试。GET（幂等）在 MaxRetries=2 下应访问服务端 3 次；POST（非幂等）
// 只应访问 1 次——不得重投，否则会造成跨服务重复副作用。
func TestDo_ConnectionError_RetryGatedByMethod(t *testing.T) {
	cases := []struct {
		name         string
		method       string
		wantAttempts int32
	}{
		{"GET retries on connection error", http.MethodGet, 3},
		{"POST does not retry on connection error", http.MethodPost, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			srv := dropConnServer(t, &hits)
			defer srv.Close()

			c := NewClient(Config{
				Timeout:    2 * time.Second,
				MaxRetries: 2,
				RetryWait:  time.Millisecond,
			}, nil)

			req, err := http.NewRequestWithContext(context.Background(), tc.method, srv.URL, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}

			if _, err := c.Do(context.Background(), req); err == nil {
				t.Fatal("expected error from dropped connection, got nil")
			}

			if got := atomic.LoadInt32(&hits); got != tc.wantAttempts {
				t.Fatalf("%s attempts = %d, want %d", tc.method, got, tc.wantAttempts)
			}
		})
	}
}

func TestNewClient_TransportPoolDefaults(t *testing.T) {
	c := NewClient(Config{}, nil)

	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.http.Transport)
	}
	if tr.MaxIdleConns != 256 {
		t.Errorf("MaxIdleConns = %d, want 256", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 64 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 64", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.MaxConnsPerHost != 0 {
		t.Errorf("MaxConnsPerHost = %d, want 0 (unlimited)", tr.MaxConnsPerHost)
	}
	// A custom DialContext disables HTTP/2 unless ForceAttemptHTTP2 is set;
	// guard that non-obvious correctness setting against future regressions.
	if !tr.ForceAttemptHTTP2 {
		t.Error("ForceAttemptHTTP2 = false, want true (custom DialContext otherwise disables HTTP/2)")
	}
}

func TestNewClient_TransportPoolOverrides(t *testing.T) {
	c := NewClient(Config{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		MaxConnsPerHost:     7,
		IdleConnTimeout:     30 * time.Second,
	}, nil)

	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.http.Transport)
	}
	if tr.MaxIdleConns != 10 {
		t.Errorf("MaxIdleConns = %d, want 10", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 5 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 5", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxConnsPerHost != 7 {
		t.Errorf("MaxConnsPerHost = %d, want 7", tr.MaxConnsPerHost)
	}
	if tr.IdleConnTimeout != 30*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 30s", tr.IdleConnTimeout)
	}
}

func TestReadBodyLimited(t *testing.T) {
	// Default max response body bytes is 10 MiB.
	c := NewClient(Config{}, nil)
	if c.cfg.MaxResponseBodyBytes != defaultMaxResponseBodyBytes {
		t.Fatalf("default MaxResponseBodyBytes = %d, want %d", c.cfg.MaxResponseBodyBytes, defaultMaxResponseBodyBytes)
	}

	// Exact limit passes.
	b, err := readBodyLimited(strings.NewReader("12345"), 5)
	if err != nil || string(b) != "12345" {
		t.Fatalf("exact limit: got (%q, %v), want (12345, nil)", b, err)
	}

	// Exceeding limit by 1 byte returns ErrResponseTooLarge.
	_, err = readBodyLimited(strings.NewReader("123456"), 5)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("exceeded limit: err = %v, want ErrResponseTooLarge", err)
	}

	// Negative limit disables cap.
	b, err = readBodyLimited(strings.NewReader("1234567890"), -1)
	if err != nil || string(b) != "1234567890" {
		t.Fatalf("disabled cap: got (%q, %v), want (1234567890, nil)", b, err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		header string
		want   time.Duration
		ok     bool
	}{
		{"", 0, false},
		{"  ", 0, false},
		{"0", 0, true},
		{"5", 5 * time.Second, true},
		{"-3", 0, false},
		{"not-a-date", 0, false},
		{"99999999999", time.Duration(math.MaxInt64), true},
		{now.Add(12 * time.Second).Format(http.TimeFormat), 12 * time.Second, true},
		{now.Add(-5 * time.Second).Format(http.TimeFormat), 0, true},
	}

	for _, tc := range tests {
		got, ok := parseRetryAfter(tc.header, now)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.header, got, ok, tc.want, tc.ok)
		}
	}
}

func TestDo_RetryAfterHonoredAndCancellable(t *testing.T) {
	t.Run("Retry-After zero retries immediately without waiting for backoff", func(t *testing.T) {
		var attempts atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"0"}},
					Body:       io.NopCloser(strings.NewReader("rate limited")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("ok")),
			}, nil
		})

		c := NewClientWithTransport(Config{
			Timeout:    2 * time.Second,
			MaxRetries: 2,
			RetryWait:  5 * time.Second, // would fail test if Retry-After were ignored
		}, rt, nil)

		start := time.Now()
		resp, err := c.Get(context.Background(), "https://api.example.com/items")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.String() != "ok" {
			t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, resp.String())
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if time.Since(start) > time.Second {
			t.Fatalf("took %v; Retry-After: 0 was ignored", time.Since(start))
		}
	})

	t.Run("context cancellation interrupts Retry-After wait", func(t *testing.T) {
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": []string{"10"}},
				Body:       io.NopCloser(strings.NewReader("busy")),
			}, nil
		})
		c := NewClientWithTransport(Config{
			Timeout:    10 * time.Second,
			MaxRetries: 1,
			RetryWait:  time.Millisecond,
		}, rt, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		_, err := c.Get(ctx, "https://api.example.com/items")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
	})
}

func TestDo_SpanKindClientAndURLRedaction(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	var logBuf bytes.Buffer
	logger := log.NewDefault(log.LevelDebug, log.WithOutput(&logBuf), log.WithJSON())

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	c := NewClientWithTransport(Config{Timeout: time.Second}, rt, logger)

	rawURL := "https://alice:topsecret@api.example.com/v1/data?api_key=sk_live_999&page=2"
	resp, err := c.Get(context.Background(), rawURL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans count = %d, want 1", len(spans))
	}
	sp := spans[0]
	if sp.SpanKind != trace.SpanKindClient {
		t.Errorf("SpanKind = %v, want SpanKindClient", sp.SpanKind)
	}
	if sp.Name != "HTTP GET" {
		t.Errorf("span Name = %q, want low-cardinality %q", sp.Name, "HTTP GET")
	}
	attrs := make(map[string]string)
	for _, a := range sp.Attributes {
		attrs[string(a.Key)] = a.Value.Emit()
	}
	if attrs["http.request.method"] != http.MethodGet {
		t.Errorf("http.request.method = %q, want GET", attrs["http.request.method"])
	}
	if attrs["server.address"] != "api.example.com" {
		t.Errorf("server.address = %q, want api.example.com", attrs["server.address"])
	}
	if attrs["http.response.status_code"] != "200" {
		t.Errorf("http.response.status_code = %q, want 200", attrs["http.response.status_code"])
	}
	for _, leaked := range []string{"topsecret", "sk_live_999"} {
		if strings.Contains(attrs["url.full"], leaked) {
			t.Errorf("span url.full leaked %q: %q", leaked, attrs["url.full"])
		}
		if strings.Contains(logBuf.String(), leaked) {
			t.Errorf("debug log leaked %q: %s", leaked, logBuf.String())
		}
	}
	if !strings.Contains(attrs["url.full"], "page=2") {
		t.Errorf("span url.full lost non-sensitive query param: %q", attrs["url.full"])
	}
}

func TestDo_NilRequestAndErrorSpanStatuses(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/retry-cancel" {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": []string{"10"}},
				Body:       io.NopCloser(strings.NewReader("busy")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("bad gateway")),
		}, nil
	})
	c := NewClientWithTransport(Config{Timeout: time.Second, MaxRetries: 1, RetryWait: time.Millisecond}, rt, nil)

	// Nil request and nil URL return errors instead of panicking.
	if _, err := c.Do(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil request")
	}
	if _, err := c.Do(context.Background(), &http.Request{Method: http.MethodGet}); err == nil {
		t.Fatal("expected error for nil request URL")
	}

	// Final >= 400 response marks client span as Error.
	exporter.Reset()
	resp, err := c.Get(context.Background(), "https://api.example.com/fail")
	if err != nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got (%v, %v), want 502", resp, err)
	}
	if spans := exporter.GetSpans(); len(spans) != 1 || spans[0].Status.Code != codes.Error {
		t.Fatalf("expected Error span status on 502 response, got %+v", spans)
	}

	// Context cancellation during Retry-After wait also marks span as Error.
	exporter.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Get(ctx, "https://api.example.com/retry-cancel"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if spans := exporter.GetSpans(); len(spans) != 1 || spans[0].Status.Code != codes.Error {
		t.Fatalf("expected Error span status on retry-wait timeout, got %+v", spans)
	}
}
