package oauth

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"
)

const (
	defaultTimeout = 10 * time.Second
	tracerName     = "github.com/shiliu-ai/go-atlas/pillar/oauth"
)

// ProviderConfig holds OAuth2 provider configuration.
type ProviderConfig struct {
	ClientID     string        `mapstructure:"client_id"`
	ClientSecret string        `mapstructure:"client_secret"`
	RedirectURL  string        `mapstructure:"redirect_url"`
	AuthURL      string        `mapstructure:"auth_url"`
	TokenURL     string        `mapstructure:"token_url"`
	Scopes       []string      `mapstructure:"scopes"`
	Timeout      time.Duration `mapstructure:"timeout"` // Default: 10s
}

// Provider wraps an OAuth2 config for a specific identity provider.
type Provider struct {
	name       string
	config     oauth2.Config
	httpClient *http.Client
}

// NewProvider creates an OAuth2 provider with a bounded HTTP timeout (default 10s).
func NewProvider(name string, cfg ProviderConfig) *Provider {
	return newProviderWithTransport(name, cfg, nil)
}

func newProviderWithTransport(name string, cfg ProviderConfig, transport http.RoundTripper) *Provider {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Provider{
		name: name,
		config: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint: oauth2.Endpoint{
				AuthURL:  cfg.AuthURL,
				TokenURL: cfg.TokenURL,
			},
			Scopes: cfg.Scopes,
		},
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
	}
}

// AuthCodeURL returns the URL for the authorization code flow.
func (p *Provider) AuthCodeURL(state string, opts ...oauth2.AuthCodeOption) string {
	return p.config.AuthCodeURL(state, opts...)
}

// Exchange trades an authorization code for a token. Pass
// oauth2.SetAuthURLParam("redirect_uri", uri) when the caller used a
// callback URL different from the configured RedirectURL — RFC 6749 §4.1.3
// requires the redirect_uri sent here to match the one used in authorize.
//
// Uses the provider's timeout-bounded HTTP client unless the caller already
// injected a custom client via oauth2.HTTPClient in ctx.
func (p *Provider) Exchange(ctx context.Context, code string, opts ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, span := otel.Tracer(tracerName).Start(ctx, "oauth.Exchange",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("oauth.provider", p.name)),
	)
	defer span.End()

	if ctx.Value(oauth2.HTTPClient) == nil && p.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, p.httpClient)
	}
	token, err := p.config.Exchange(ctx, code, opts...)
	if err != nil {
		wrapped := fmt.Errorf("oauth: %s exchange: %w", p.name, err)
		span.RecordError(wrapped)
		span.SetStatus(codes.Error, wrapped.Error())
		return nil, wrapped
	}
	return token, nil
}

// Client returns a ready-to-use *http.Client authenticated with token,
// inheriting the provider's configured timeout and shared HTTP transport
// (or honoring a custom *http.Client injected via oauth2.HTTPClient in ctx).
func (p *Provider) Client(ctx context.Context, token *oauth2.Token) *http.Client {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := defaultTimeout
	var base http.RoundTripper
	if p.httpClient != nil {
		if p.httpClient.Timeout > 0 {
			timeout = p.httpClient.Timeout
		}
		base = p.httpClient.Transport
	}
	if custom, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok && custom != nil {
		if custom.Timeout > 0 {
			timeout = custom.Timeout
		}
		if custom.Transport != nil {
			base = custom.Transport
		}
	} else if p.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, p.httpClient)
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &oauth2.Transport{
			Source: p.config.TokenSource(ctx, token),
			Base:   base,
		},
	}
}

// ProviderName returns the provider name.
func (p *Provider) ProviderName() string { return p.name }
