package oauth

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"

	"github.com/shiliu-ai/go-atlas/atlas"
	"github.com/shiliu-ai/go-atlas/pillar/httpclient"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProvider_AuthCodeURL_Exchange_Client(t *testing.T) {
	p := NewProvider("example-idp", ProviderConfig{
		ClientID:     "client-123",
		ClientSecret: "secret-456",
		RedirectURL:  "https://app.example.com/callback",
		AuthURL:      "https://idp.example.com/oauth/authorize",
		TokenURL:     "https://idp.example.com/oauth/token",
		Scopes:       []string{"openid", "email"},
	})

	if p.ProviderName() != "example-idp" {
		t.Fatalf("ProviderName = %q, want example-idp", p.ProviderName())
	}

	authURL := p.AuthCodeURL("state-xyz", oauth2.SetAuthURLParam("prompt", "consent"))
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse AuthCodeURL: %v", err)
	}
	q := u.Query()
	if q.Get("client_id") != "client-123" || q.Get("state") != "state-xyz" || q.Get("prompt") != "consent" {
		t.Fatalf("unexpected AuthCodeURL query: %v", q)
	}
	if q.Get("redirect_uri") != "https://app.example.com/callback" {
		t.Fatalf("redirect_uri = %q", q.Get("redirect_uri"))
	}

	// Test Exchange offline via oauth2.HTTPClient context override (no socket).
	var gotForm url.Values
	fakeHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			gotForm, _ = url.ParseQuery(string(body))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok_abc","token_type":"Bearer","expires_in":3600}`)),
			}, nil
		}),
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, fakeHTTP)

	tok, err := p.Exchange(ctx, "auth-code-1", oauth2.SetAuthURLParam("redirect_uri", "https://alt.example.com/cb"))
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if tok.AccessToken != "tok_abc" {
		t.Fatalf("AccessToken = %q, want tok_abc", tok.AccessToken)
	}
	if gotForm.Get("code") != "auth-code-1" || gotForm.Get("redirect_uri") != "https://alt.example.com/cb" {
		t.Fatalf("unexpected token request form: %v", gotForm)
	}

	client := p.Client(context.Background(), tok)
	if client == nil || client.Timeout != defaultTimeout {
		t.Fatalf("expected *http.Client with default timeout %v, got %+v", defaultTimeout, client)
	}
	tr, ok := client.Transport.(*oauth2.Transport)
	if !ok || tr.Source == nil {
		t.Fatalf("expected *oauth2.Transport with TokenSource, got %T", client.Transport)
	}

	// Custom oauth2.HTTPClient in ctx propagates both Timeout and Base Transport.
	customRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	customCtx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{
		Timeout:   2 * time.Second,
		Transport: customRT,
	})
	customClient := p.Client(customCtx, tok)
	if customClient.Timeout != 2*time.Second {
		t.Fatalf("customClient.Timeout = %v, want 2s", customClient.Timeout)
	}
	if customClient.Transport.(*oauth2.Transport).Base == nil {
		t.Fatal("expected customClient Transport.Base to inherit custom RoundTripper")
	}

	// Exchange error includes provider name.
	errHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			}, nil
		}),
	}
	_, err = p.Exchange(context.WithValue(context.Background(), oauth2.HTTPClient, errHTTP), "bad-code")
	if err == nil || !strings.Contains(err.Error(), "example-idp") {
		t.Fatalf("expected error mentioning provider name, got %v", err)
	}
}

func TestPillar_LifecycleAndLookup(t *testing.T) {
	dir := t.TempDir()
	cfg := `
server:
  mode: test
oauth:
  github:
    client_id: gh-id
    client_secret: gh-secret
    auth_url: https://idp.example.com/auth
    token_url: https://idp.example.com/token
    redirect_url: https://app.example.com/cb/github
    timeout: 4s
  google:
    client_id: g-id
    client_secret: g-secret
    auth_url: https://idp2.example.com/auth
    token_url: https://idp2.example.com/token
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	a, err := atlas.NewE("test-oauth",
		atlas.WithConfigPaths(dir),
		httpclient.Pillar(),
		Pillar(),
	)
	if err != nil {
		t.Fatalf("atlas.NewE: %v", err)
	}

	hc := httpclient.Of(a)
	mgr := Of(a)
	if mgr.Name() != "oauth" {
		t.Fatalf("Name = %q, want oauth", mgr.Name())
	}

	names := mgr.Names()
	slices.Sort(names)
	if !slices.Equal(names, []string{"github", "google"}) {
		t.Fatalf("Names = %v, want [github google]", names)
	}

	p := mgr.MustGet("github")
	if p.ProviderName() != "github" {
		t.Fatalf("ProviderName = %q, want github", p.ProviderName())
	}
	if p.httpClient.Timeout != 4*time.Second {
		t.Fatalf("github Timeout = %v, want 4s", p.httpClient.Timeout)
	}
	if p.httpClient.Transport != hc.Transport() {
		t.Fatal("expected oauth provider to reuse httpclient.Pillar() Transport")
	}
	if c := p.Client(context.Background(), &oauth2.Token{AccessToken: "t"}); c.Timeout != 4*time.Second {
		t.Fatalf("Client().Timeout = %v, want 4s", c.Timeout)
	}

	if _, err := mgr.Get("unknown"); err == nil {
		t.Fatal("expected error for unknown provider")
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected MustGet(unknown) to panic")
			}
		}()
		_ = mgr.MustGet("unknown")
	}()

	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProvider_Exchange_EmitsClientSpanWithoutSecrets(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	}()

	p := NewProvider("github", ProviderConfig{
		ClientID:     "cid",
		ClientSecret: "super-secret-oauth",
		TokenURL:     "https://idp.example.com/oauth/token",
	})

	// 1) Successful exchange
	okClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok_secret_123","token_type":"Bearer"}`)),
			}, nil
		}),
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, okClient)
	if _, err := p.Exchange(ctx, "auth-code-xyz"); err != nil {
		t.Fatalf("Exchange success: %v", err)
	}

	// 2) Failed exchange
	errClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			}, nil
		}),
	}
	ctxErr := context.WithValue(context.Background(), oauth2.HTTPClient, errClient)
	if _, err := p.Exchange(ctxErr, "bad-code-xyz"); err == nil {
		t.Fatal("expected Exchange error")
	}

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	if spans[0].Name != "oauth.Exchange" || spans[0].SpanKind != trace.SpanKindClient {
		t.Fatalf("span[0] = name:%q kind:%v", spans[0].Name, spans[0].SpanKind)
	}
	if spans[1].Status.Code != codes.Error {
		t.Fatalf("span[1] status = %v, want Error", spans[1].Status)
	}
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			val := attr.Value.Emit()
			if strings.Contains(val, "super-secret-oauth") || strings.Contains(val, "tok_secret_123") || strings.Contains(val, "auth-code-xyz") {
				t.Fatalf("span %q leaked secret in attribute %s=%q", sp.Name, attr.Key, val)
			}
		}
	}
}
