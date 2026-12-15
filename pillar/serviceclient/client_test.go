package serviceclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/atlas"
	"github.com/shiliu-ai/go-atlas/pillar/httpclient"
)

type stubService struct {
	name       string
	statusCode int
	body       string
	err        error
	lastMethod string
	lastPath   string
}

func (s *stubService) Name() string { return s.name }

func (s *stubService) DoRaw(_ context.Context, method, path string, _ any, _ ...RequestOption) (*httpclient.Response, error) {
	s.lastMethod = method
	s.lastPath = path
	if s.err != nil {
		return nil, s.err
	}
	return httpclient.NewResponse(&http.Response{StatusCode: s.statusCode}, []byte(s.body)), nil
}

func TestDo_SuccessUnwrapsEnvelope(t *testing.T) {
	svc := &stubService{
		name:       "account",
		statusCode: http.StatusOK,
		body:       `{"code":0,"message":"ok","data":{"id":"u-1","name":"Alice"}}`,
	}

	var got struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := Get(context.Background(), svc, "/v1/users/u-1", &got); err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got.ID != "u-1" || got.Name != "Alice" {
		t.Fatalf("got %+v, want {ID:u-1 Name:Alice}", got)
	}
}

func TestDo_Non2xxUnwrapsStandardAtlasEnvelope(t *testing.T) {
	svc := &stubService{
		name:       "account",
		statusCode: http.StatusNotFound,
		body:       `{"code":404,"message":"user not found","data":null,"trace_id":"abc"}`,
	}

	var dst map[string]any
	err := Get(context.Background(), svc, "/v1/users/missing", &dst)
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var svcErr *ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("expected *ServiceError, got %T: %v", err, err)
	}
	if svcErr.Code() != errors.CodeNotFound {
		t.Fatalf("Code = %d, want %d", svcErr.Code(), errors.CodeNotFound)
	}
	if svcErr.Message() != "user not found" {
		t.Fatalf("Message = %q, want %q (must unwrap JSON envelope, not raw body)", svcErr.Message(), "user not found")
	}
	// Must unwrap to *errors.Error with preserved HTTP status.
	ae := errors.FromError(err)
	if ae == nil {
		t.Fatal("FromError returned nil")
	}
	if ae.HTTPStatus() != http.StatusNotFound {
		t.Fatalf("HTTPStatus = %d, want 404", ae.HTTPStatus())
	}
	if !errors.Is(err, errors.ErrNotFound) {
		t.Fatal("expected errors.Is(err, errors.ErrNotFound) to be true")
	}
}

func TestDo_Non2xxNonJSONFallsBackToHTTPStatusMessage(t *testing.T) {
	svc := &stubService{
		name:       "gateway",
		statusCode: http.StatusBadGateway,
		body:       `<html>502 Bad Gateway</html>`,
	}

	var dst map[string]any
	err := Get(context.Background(), svc, "/v1/ping", &dst)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var svcErr *ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("expected *ServiceError, got %T", err)
	}
	if svcErr.Code() != errors.CodeBadGateway {
		t.Fatalf("Code = %d, want 502", svcErr.Code())
	}
	if !strings.Contains(svcErr.Message(), "HTTP 502") || !strings.Contains(svcErr.Message(), "502 Bad Gateway") {
		t.Fatalf("unexpected fallback message: %q", svcErr.Message())
	}
}

func TestDo_Non2xxJSONWithoutMessageFallsBack(t *testing.T) {
	svc := &stubService{
		name:       "thirdparty",
		statusCode: http.StatusBadRequest,
		body:       `{"code":1001,"error":"missing field"}`,
	}

	var dst map[string]any
	err := Get(context.Background(), svc, "/v1/items", &dst)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var svcErr *ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("expected *ServiceError, got %T", err)
	}
	if !strings.Contains(svcErr.Message(), "HTTP 400") || !strings.Contains(svcErr.Message(), "missing field") {
		t.Fatalf("expected HTTP status fallback when message is empty, got %q", svcErr.Message())
	}
}

func TestDo_200WithBusinessErrorCode(t *testing.T) {
	svc := &stubService{
		name:       "billing",
		statusCode: http.StatusOK,
		body:       `{"code":100001,"message":"insufficient balance","data":null}`,
	}

	var dst map[string]any
	err := Post(context.Background(), svc, "/v1/charge", map[string]any{"amount": 100}, &dst)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var svcErr *ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("expected *ServiceError, got %T", err)
	}
	if svcErr.Code() != 100001 || svcErr.Message() != "insufficient balance" {
		t.Fatalf("got code=%d msg=%q, want 100001 / insufficient balance", svcErr.Code(), svcErr.Message())
	}
}

func TestForwardHeaders_IncludesAcceptLanguageAndCustomHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(ForwardHeaders("X-Tenant-ID"))

	var outReq *http.Request
	engine.GET("/test", func(c *gin.Context) {
		outReq, _ = http.NewRequestWithContext(c.Request.Context(), http.MethodGet, "http://downstream/v1/x", nil)
		forwardHeaders(c.Request.Context(), outReq, true)
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("X-Request-ID", "req-1")
	req.Header.Set("X-Tenant-ID", "tenant-42")
	req.Header.Set("X-Secret-Not-Forwarded", "drop-me")
	engine.ServeHTTP(w, req)

	if outReq == nil {
		t.Fatal("handler did not run")
	}
	for k, want := range map[string]string{
		"Authorization":   "Bearer tok",
		"Accept-Language": "zh-CN,zh;q=0.9",
		"X-Request-ID":    "req-1",
		"X-Tenant-ID":     "tenant-42",
	} {
		if got := outReq.Header.Get(k); got != want {
			t.Errorf("forwarded header %s = %q, want %q", k, got, want)
		}
	}
	if got := outReq.Header.Get("X-Secret-Not-Forwarded"); got != "" {
		t.Errorf("unexpected header forwarded: %q", got)
	}
}

func TestForwardHeaders_RespectsForwardAuthFalse(t *testing.T) {
	ctx := WithHeaders(context.Background(), http.Header{
		"Authorization":   {"Bearer sensitive-jwt"},
		"Accept-Language": {"en-US"},
		"X-Request-Id":    {"req-9"},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://external/v1/data", nil)
	forwardHeaders(ctx, req, false)

	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization leaked when forwardAuth=false: %q", got)
	}
	if got := req.Header.Get("Accept-Language"); got != "en-US" {
		t.Fatalf("Accept-Language = %q, want en-US", got)
	}
	if got := req.Header.Get("X-Request-ID"); got != "req-9" {
		t.Fatalf("X-Request-ID = %q, want req-9", got)
	}
}

func TestNewClient_DefaultAndCustomHealthPathAndForwardAuth(t *testing.T) {
	c1 := newClient("account", ServiceConfig{BaseURL: "http://account:8080"}, httpclient.Config{}, nil, nil)
	if c1.healthPath != "/healthz" {
		t.Fatalf("default healthPath = %q, want /healthz", c1.healthPath)
	}
	if !c1.forwardAuth {
		t.Fatal("default forwardAuth = false, want true")
	}

	disableAuth := false
	c2 := newClient("legacy", ServiceConfig{
		BaseURL:     "http://legacy:8080",
		HealthPath:  "/health",
		ForwardAuth: &disableAuth,
	}, httpclient.Config{}, nil, nil)
	if c2.healthPath != "/health" {
		t.Fatalf("custom healthPath = %q, want /health", c2.healthPath)
	}
	if c2.forwardAuth {
		t.Fatal("explicit forward_auth=false was not honoured")
	}
}

func TestPillar_SharesTransportAcrossServicesAndHTTPClient(t *testing.T) {
	dir := t.TempDir()
	yamlContent := `services:
  svc-a:
    base_url: "http://svc-a:8080"
  svc-b:
    base_url: "http://svc-b:8080"
    forward_auth: false
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := atlas.NewE("svc-transport-test",
		atlas.WithConfigPaths(dir),
		httpclient.Pillar(),
		Pillar(),
	)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}

	hc := httpclient.Of(a)
	mgr := Of(a)
	svcA := mgr.MustGet("svc-a")
	svcB := mgr.MustGet("svc-b")

	if svcA.http.Transport() != hc.Transport() || svcB.http.Transport() != hc.Transport() {
		t.Fatal("serviceclient clients did not share httpclient Pillar's Transport")
	}
	if !svcA.forwardAuth || svcB.forwardAuth {
		t.Fatalf("forwardAuth mismatch: svcA=%v svcB=%v, want true/false", svcA.forwardAuth, svcB.forwardAuth)
	}
}

func TestDo_PropagatesErrorEnvelopeDetails(t *testing.T) {
	t.Run("non-2xx error preserves non-null data details", func(t *testing.T) {
		svc := &stubService{
			name:       "account",
			statusCode: http.StatusBadRequest,
			body:       `{"code":400,"message":"email is invalid","data":[{"field":"email","tag":"email","message":"email is invalid"}]}`,
		}
		err := Post[any](context.Background(), svc, "/v1/users", nil, nil)
		if err == nil {
			t.Fatal("expected error")
		}
		var se *ServiceError
		if !errors.As(err, &se) {
			t.Fatalf("expected *ServiceError, got %T", err)
		}
		raw, ok := se.Details().(json.RawMessage)
		if !ok || !strings.Contains(string(raw), `"field":"email"`) {
			t.Fatalf("se.Details() = %#v, want json.RawMessage with email field error", se.Details())
		}
		// Unwrapped *errors.Error carries the same details for response.Err.
		ae := errors.FromError(err)
		if ae == nil || ae.Details() == nil {
			t.Fatalf("expected unwrapped *errors.Error to preserve Details")
		}
	})

	t.Run("200 business error with null data leaves Details nil", func(t *testing.T) {
		svc := &stubService{
			name:       "account",
			statusCode: http.StatusOK,
			body:       `{"code":10001,"message":"quota exceeded","data":null}`,
		}
		err := Get[any](context.Background(), svc, "/v1/quota", nil)
		if err == nil {
			t.Fatal("expected error")
		}
		var se *ServiceError
		if !errors.As(err, &se) {
			t.Fatalf("expected *ServiceError, got %T", err)
		}
		if se.Details() != nil {
			t.Fatalf("se.Details() = %#v, want nil for null data", se.Details())
		}
	})
}

func TestDo_OTelSpanKindLowCardinalityAndUnmarshalError(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	t.Run("success span uses SpanKindClient and low-cardinality name", func(t *testing.T) {
		exporter.Reset()
		svc := &stubService{
			name:       "account",
			statusCode: http.StatusOK,
			body:       `{"code":0,"message":"ok","data":{"id":"u-99"}}`,
		}
		var dst map[string]string
		if err := Get(context.Background(), svc, "/v1/users/u-99", &dst); err != nil {
			t.Fatalf("Get: %v", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		sp := spans[0]
		if sp.SpanKind != trace.SpanKindClient {
			t.Errorf("SpanKind = %v, want SpanKindClient", sp.SpanKind)
		}
		if sp.Name != "SVC account GET" {
			t.Errorf("span Name = %q, want low-cardinality %q", sp.Name, "SVC account GET")
		}
		if sp.InstrumentationScope.Name != "github.com/shiliu-ai/go-atlas/pillar/serviceclient" {
			t.Errorf("scope = %q", sp.InstrumentationScope.Name)
		}
		attrs := make(map[string]string)
		for _, a := range sp.Attributes {
			attrs[string(a.Key)] = a.Value.Emit()
		}
		if attrs["http.response.status_code"] != "200" {
			t.Errorf("http.response.status_code = %q, want 200", attrs["http.response.status_code"])
		}
		if attrs["service.path"] != "/v1/users/u-99" {
			t.Errorf("service.path = %q, want /v1/users/u-99", attrs["service.path"])
		}
	})

	t.Run("invalid JSON marks span as Error", func(t *testing.T) {
		exporter.Reset()
		svc := &stubService{
			name:       "account",
			statusCode: http.StatusOK,
			body:       `{not-json`,
		}
		var dst map[string]string
		if err := Get(context.Background(), svc, "/v1/users/1", &dst); err == nil {
			t.Fatal("expected unmarshal error")
		}
		spans := exporter.GetSpans()
		if len(spans) != 1 || spans[0].Status.Code != codes.Error {
			t.Fatalf("expected Error span status on unmarshal failure, got %+v", spans)
		}
	})
}
