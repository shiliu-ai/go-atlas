package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/log"
	"github.com/shiliu-ai/go-atlas/internal/redact"
)

const (
	defaultMaxResponseBodyBytes int64         = 10 << 20 // 10 MiB
	defaultMaxRetryAfter        time.Duration = 30 * time.Second
)

// ErrResponseTooLarge is returned when an upstream HTTP response body exceeds
// Config.MaxResponseBodyBytes.
var ErrResponseTooLarge = errors.New("httpclient: response body exceeds max_response_body_bytes")

// Config holds HTTP client configuration.
type Config struct {
	Timeout    time.Duration `mapstructure:"timeout"`
	MaxRetries int           `mapstructure:"max_retries"`
	RetryWait  time.Duration `mapstructure:"retry_wait"`

	// MaxResponseBodyBytes caps how many bytes are buffered from an upstream
	// response body, protecting against OOM from misbehaving upstreams.
	// Zero defaults to 10 MiB; a negative value disables the cap.
	MaxResponseBodyBytes int64 `mapstructure:"max_response_body_bytes"`

	// Connection pool tuning. Zero values fall back to sane defaults in
	// NewClient. Defaults target a single upstream host (e.g. an internal
	// LB domain), where net/http's default MaxIdleConnsPerHost of 2 causes
	// excessive reconnects under concurrency.
	MaxIdleConns        int           `mapstructure:"max_idle_conns"`
	MaxIdleConnsPerHost int           `mapstructure:"max_idle_conns_per_host"`
	MaxConnsPerHost     int           `mapstructure:"max_conns_per_host"`
	IdleConnTimeout     time.Duration `mapstructure:"idle_conn_timeout"`

	// SSRFGuard enables dial-time SSRF protection: only http/https schemes are
	// allowed, environment HTTP proxies are disabled on the managed transport,
	// and resolved destination IPs in private, loopback, link-local (IMDS),
	// CGNAT, multicast, or special-use ranges are rejected before connect(2).
	// Default false so internal microservice calls (e.g. serviceclient) are
	// unaffected; enable for outbound clients fetching user-supplied URLs or
	// delivering webhooks.
	SSRFGuard bool `mapstructure:"ssrf_guard"`
	// SSRFAllowedCIDRs lists CIDR blocks or single IPs (e.g. "10.20.0.0/16")
	// exempted from SSRFGuard. Ignored when SSRFGuard is false.
	SSRFAllowedCIDRs []string `mapstructure:"ssrf_allowed_cidrs"`
}

type clientMetrics struct {
	once     sync.Once
	duration metric.Float64Histogram
}

// Client is an HTTP client with timeout, retry, tracing, metrics, and logging.
type Client struct {
	http           *http.Client
	cfg            Config
	logger         log.Logger
	metrics        clientMetrics
	configErr      error
	ssrfGuardOpt   bool
	ssrfAllowedOpt []string
}

func (c *Client) recordDuration(ctx context.Context, method, host string, statusCode int, errorType string, d time.Duration) {
	c.metrics.once.Do(func() {
		meter := otel.Meter("github.com/shiliu-ai/go-atlas/pillar/httpclient")
		c.metrics.duration, _ = meter.Float64Histogram(
			"http.client.request.duration",
			metric.WithDescription("Duration of outbound HTTP client requests"),
			metric.WithUnit("s"),
		)
	})
	if c.metrics.duration == nil {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String("http.request.method", method),
		attribute.String("server.address", host),
	}
	if statusCode > 0 {
		attrs = append(attrs, attribute.Int("http.response.status_code", statusCode))
	}
	if errorType != "" {
		attrs = append(attrs, attribute.String("error.type", errorType))
	}
	c.metrics.duration.Record(ctx, d.Seconds(), metric.WithAttributes(attrs...))
}

// NewClient creates a new Client with its own tuned http.Transport.
func NewClient(cfg Config, logger log.Logger) *Client {
	return NewClientWithTransport(cfg, nil, logger)
}

// NewClientWithTransport creates a new Client sharing the supplied RoundTripper
// (for example, so multiple serviceclient.Clients share one connection pool
// while keeping independent timeouts and retry policies). If transport is nil,
// a new tuned *http.Transport is created from cfg.
func NewClientWithTransport(cfg Config, transport http.RoundTripper, logger log.Logger) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.RetryWait <= 0 {
		cfg.RetryWait = 500 * time.Millisecond
	}
	if cfg.MaxResponseBodyBytes == 0 {
		cfg.MaxResponseBodyBytes = defaultMaxResponseBodyBytes
	}
	if cfg.MaxIdleConns == 0 {
		cfg.MaxIdleConns = 256
	}
	if cfg.MaxIdleConnsPerHost == 0 {
		cfg.MaxIdleConnsPerHost = 64
	}
	// MaxConnsPerHost == 0 means unlimited (net/http default); leave as configured.
	if cfg.IdleConnTimeout == 0 {
		cfg.IdleConnTimeout = 90 * time.Second
	}
	if logger == nil {
		logger = log.Global()
	}

	var (
		configErr error
		allowed   []netip.Prefix
	)
	if cfg.SSRFGuard {
		allowed, configErr = parseAllowedPrefixes(cfg.SSRFAllowedCIDRs)
	}

	if transport == nil {
		dialer := &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		proxyFn := http.ProxyFromEnvironment
		if cfg.SSRFGuard {
			// Enforce IP checks inside net.Dialer.Control (post-DNS, pre-connect)
			// and disable ambient HTTP_PROXY because a proxy resolves DNS on the
			// proxy host and would bypass dial-level SSRF inspection.
			dialer.Control = ssrfControl(allowed)
			proxyFn = nil
		}
		transport = &http.Transport{
			Proxy:                 proxyFn,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          cfg.MaxIdleConns,
			MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
			MaxConnsPerHost:       cfg.MaxConnsPerHost,
			IdleConnTimeout:       cfg.IdleConnTimeout,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}

	httpClient := &http.Client{Transport: transport}
	if cfg.SSRFGuard {
		httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return validateSSRFScheme(req.URL)
		}
	}

	return &Client{
		// Timeout is enforced per attempt in Do() when the caller's context
		// has no deadline, so explicit caller deadlines (e.g.
		// serviceclient.WithTimeout(30s)) can both tighten and extend timeouts.
		http:      httpClient,
		cfg:       cfg,
		logger:    logger,
		configErr: configErr,
	}
}

// Transport returns the underlying http.RoundTripper so sibling Pillars (such
// as serviceclient) can reuse this client's connection pool.
func (c *Client) Transport() http.RoundTripper {
	if c == nil || c.http == nil {
		return nil
	}
	return c.http.Transport
}

// Response wraps http.Response with convenient helpers.
type Response struct {
	*http.Response
	body []byte
}

// NewResponse constructs a Response from an *http.Response and its body bytes.
// Useful for building fakes/mocks (e.g. implementing serviceclient.Service in tests).
func NewResponse(resp *http.Response, body []byte) *Response {
	return &Response{Response: resp, body: body}
}

// Bytes returns the response body as bytes.
func (r *Response) Bytes() []byte { return r.body }

// String returns the response body as string.
func (r *Response) String() string { return string(r.body) }

// JSON decodes the response body into dst.
func (r *Response) JSON(dst any) error {
	return json.Unmarshal(r.body, dst)
}

// retryableStatusCodes defines which HTTP status codes should trigger a retry.
var retryableStatusCodes = map[int]bool{
	http.StatusTooManyRequests:     true, // 429
	http.StatusInternalServerError: true, // 500
	http.StatusBadGateway:          true, // 502
	http.StatusServiceUnavailable:  true, // 503
	http.StatusGatewayTimeout:      true, // 504
}

// idempotentMethods are safe to retry without explicit opt-in.
var idempotentMethods = map[string]bool{
	http.MethodGet:     true,
	http.MethodHead:    true,
	http.MethodPut:     true,
	http.MethodDelete:  true,
	http.MethodOptions: true,
}

// Do executes an HTTP request with tracing, logging, and retry.
// Retries — both connection-level errors and retryable status codes — apply
// only to idempotent methods (GET, HEAD, PUT, DELETE, OPTIONS). Non-idempotent
// methods (POST, PATCH) are never retried: a connection-level error can occur
// after the request reached the server, so re-sending risks duplicate side
// effects (e.g. double charge).
func (c *Client) Do(ctx context.Context, req *http.Request) (*Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("httpclient: nil request or URL")
	}
	if c.configErr != nil {
		return nil, c.configErr
	}
	if c.cfg.SSRFGuard {
		if err := validateSSRFScheme(req.URL); err != nil {
			return nil, err
		}
	}
	safeURL := redact.URL(req.URL)

	tracer := otel.Tracer("github.com/shiliu-ai/go-atlas/pillar/httpclient")
	ctx, span := tracer.Start(ctx, "HTTP "+req.Method,
		trace.WithSpanKind(trace.SpanKindClient),
	)
	defer span.End()

	span.SetAttributes(
		attribute.String("http.request.method", req.Method),
		attribute.String("url.full", safeURL),
		attribute.String("server.address", req.URL.Hostname()),
	)

	// Inject trace context into outgoing request headers.
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	req = req.WithContext(ctx)

	canRetry := idempotentMethods[req.Method]
	attempts := c.cfg.MaxRetries + 1

	// Only buffer the request body in memory when retries can actually happen.
	// Non-retryable requests (e.g. POST/PATCH or MaxRetries == 0) stream the
	// body directly without loading large uploads into RAM.
	var bodyBytes []byte
	if req.Body != nil && canRetry && attempts > 1 {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("httpclient: read request body: %w", err)
		}
		// Make the buffered body replayable: set ContentLength and GetBody so
		// each attempt (and the transport itself) can rewind to a fresh reader.
		req.ContentLength = int64(len(bodyBytes))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyBytes)), nil
		}
	}
	var lastErr error
	_, callerHasDeadline := ctx.Deadline()

	for i := range attempts {
		if bodyBytes != nil {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		attemptReq := req
		var attemptCancel context.CancelFunc
		if !callerHasDeadline && c.cfg.Timeout > 0 {
			attemptCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
			attemptCancel = cancel
			attemptReq = req.WithContext(attemptCtx)
		}

		start := time.Now()
		resp, err := c.http.Do(attemptReq)

		if err != nil {
			if attemptCancel != nil {
				attemptCancel()
			}
			latency := time.Since(start)
			lastErr = err
			errType := "transport_error"
			if errors.Is(err, ErrSSRFBlocked) {
				errType = "ssrf_blocked"
			}
			c.recordDuration(ctx, req.Method, req.URL.Hostname(), 0, errType, latency)
			c.logger.Warn(ctx, "httpclient request failed",
				log.F("method", req.Method),
				log.F("url", safeURL),
				log.F("attempt", i+1),
				log.F("error", err),
			)
			if errors.Is(err, ErrSSRFBlocked) {
				break
			}
			// A connection-level error may mean the request already reached the
			// server and it is mid-processing (e.g. a client timeout after the
			// request was sent). Retrying a non-idempotent method here can
			// duplicate side effects (double charge), so gate on canRetry —
			// the same rule as the status-code retry path below.
			if canRetry && i < attempts-1 {
				if waitErr := backoffSleep(ctx, c.cfg.RetryWait, i); waitErr != nil {
					span.RecordError(waitErr)
					span.SetStatus(codes.Error, waitErr.Error())
					return nil, waitErr
				}
				continue
			}
			// Terminal failure: fall through to span error recording below.
			break
		}

		body, err := readBodyLimited(resp.Body, c.cfg.MaxResponseBodyBytes)
		_ = resp.Body.Close()
		if attemptCancel != nil {
			attemptCancel()
		}
		latency := time.Since(start)
		errType := ""
		if err != nil {
			if errors.Is(err, ErrResponseTooLarge) {
				errType = "response_too_large"
			} else {
				errType = "body_read_error"
			}
		}
		c.recordDuration(ctx, req.Method, req.URL.Hostname(), resp.StatusCode, errType, latency)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("httpclient: read response body: %w", err)
		}

		c.logger.Debug(ctx, "httpclient request",
			log.F("method", req.Method),
			log.F("url", safeURL),
			log.F("status", resp.StatusCode),
			log.F("latency", latency.String()),
			log.F("attempt", i+1),
		)

		span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))

		// Retry on retryable status codes, but only for idempotent methods.
		if retryableStatusCodes[resp.StatusCode] && canRetry && i < attempts-1 {
			lastErr = fmt.Errorf("httpclient: server error %d", resp.StatusCode)
			if waitErr := c.retryWait(ctx, resp, i); waitErr != nil {
				span.RecordError(waitErr)
				span.SetStatus(codes.Error, waitErr.Error())
				return nil, waitErr
			}
			continue
		}

		// Per OpenTelemetry HTTP client semantic conventions, 4xx/5xx final
		// responses mark the client span with Error status.
		if resp.StatusCode >= http.StatusBadRequest {
			span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
		}

		return &Response{Response: resp, body: body}, nil
	}

	span.RecordError(lastErr)
	span.SetStatus(codes.Error, lastErr.Error())
	return nil, fmt.Errorf("httpclient: request failed: %w", lastErr)
}

// readBodyLimited reads all bytes from r up to maxBytes. When maxBytes > 0 and
// the stream contains more than maxBytes bytes, it returns ErrResponseTooLarge.
// A non-positive maxBytes disables the limit.
func readBodyLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return io.ReadAll(r)
	}
	b, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, ErrResponseTooLarge
	}
	return b, nil
}

// retryWait waits before the next retry attempt, honoring the server's
// Retry-After header on 429/503 responses (capped to avoid unbounded waits)
// and falling back to exponential backoff with jitter otherwise.
func (c *Client) retryWait(ctx context.Context, resp *http.Response, attempt int) error {
	if resp != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
		if d, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			maxWait := defaultMaxRetryAfter
			if c.cfg.Timeout > 0 && c.cfg.Timeout < maxWait {
				maxWait = c.cfg.Timeout
			}
			if d > maxWait {
				d = maxWait
			}
			return sleepContext(ctx, d)
		}
	}
	return backoffSleep(ctx, c.cfg.RetryWait, attempt)
}

// parseRetryAfter parses an RFC 9110 §10.2.3 Retry-After header value
// (either non-negative delta-seconds or an HTTP-date).
func parseRetryAfter(header string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(header)
	if s == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		const maxDurationSeconds = math.MaxInt64 / int64(time.Second)
		if secs > maxDurationSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(s); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// sleepContext sleeps for d or returns early if ctx is cancelled.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// backoffSleep sleeps with exponential backoff + jitter, respecting context cancellation.
func backoffSleep(ctx context.Context, base time.Duration, attempt int) error {
	// Exponential: base, 2*base, 4*base, ... Cap the shift so a pathological
	// attempt count can't overflow the int64 duration to a non-positive value
	// (which would panic rand.Int64N).
	shift := min(attempt, 16)
	backoff := base << shift
	if backoff <= 0 {
		backoff = base
	}
	// Add jitter: +/-50% of backoff.
	jitter := time.Duration(rand.Int64N(int64(backoff))) - backoff/2
	backoff += jitter
	if backoff < 0 {
		backoff = base
	}
	return sleepContext(ctx, backoff)
}

// Get is a convenience method for GET requests.
func (c *Client) Get(ctx context.Context, url string) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(ctx, req)
}

// PostJSON is a convenience method for POST requests with JSON body.
func (c *Client) PostJSON(ctx context.Context, url string, body any) (*Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("httpclient: marshal body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.Do(ctx, req)
}

// PutJSON is a convenience method for PUT requests with JSON body.
func (c *Client) PutJSON(ctx context.Context, url string, body any) (*Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("httpclient: marshal body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.Do(ctx, req)
}

// Delete is a convenience method for DELETE requests.
func (c *Client) Delete(ctx context.Context, url string) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(ctx, req)
}
