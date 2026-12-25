# Atlas

[中文文档](README_CN.md)

> **Atlas** — the Titan who bears the heavens on his shoulders. He carries the sky; this framework carries your services.

A refined Go framework for building production-grade backend services. Built on Gin, designed for teams who value clarity over ceremony.

Atlas provides a cohesive set of building blocks — authentication, storage, caching, telemetry, inter-service communication, and more — wired together through a mythology-inspired **four-domain architecture**: Aether (built-in essentials), Pillar (pluggable infrastructure), and Artifact (standalone utilities), with sensible defaults and zero boilerplate.

## Quick Start

```go
package main

import (
    "github.com/gin-gonic/gin"
    "github.com/shiliu-ai/go-atlas/aether/response"
    "github.com/shiliu-ai/go-atlas/atlas"
)

func main() {
    a := atlas.New("my-service")

    a.Route(func(r *gin.RouterGroup) {
        r.GET("/health", func(c *gin.Context) {
            response.OK(c, gin.H{"status": "ok"})
        })
    })

    a.MustRun()
}
```

That's it. You get structured logging, request IDs, panic recovery, CORS, i18n, and graceful shutdown — out of the box.

## Install

```bash
go get github.com/shiliu-ai/go-atlas
```

Cloud-SDK-backed Pillars live in independent sub-modules so the core module stays free of vendor SDK dependencies. Install only what you need (import paths remain unchanged):

```bash
go get github.com/shiliu-ai/go-atlas/pillar/storage  # S3 / COS / OSS / TOS
go get github.com/shiliu-ai/go-atlas/pillar/sms      # Tencent Cloud SMS
go get github.com/shiliu-ai/go-atlas/pillar/email    # SMTP / Tencent Cloud SES
```

Requires Go 1.25+.

## Architecture

Atlas is organized into four domains. The names come from Greek mythology, but each maps directly to a familiar concept:

| Domain | Name | Myth | In conventional terms | What goes here |
|--------|------|------|-----------------------|----------------|
| Core | **Atlas** | The Titan who holds the sky | **The framework itself** | Config, server, lifecycle, middleware engine |
| Built-in | **Aether** | The divine air — everywhere, invisible | **Core libraries** (like `net/http` in stdlib) | errors, i18n, log, pagination, response, validate — always available, no setup needed |
| Extension | **Pillar** | The columns that hold up the sky | **Plugins / Modules** | auth, database, cache, storage — opt-in, with lifecycle |
| Toolkit | **Artifact** | Divine tools forged by gods | **Utility packages** (like a `utils/` folder) | crypto, ID generation, JSON helpers — pure functions, zero framework dependency |

> **Rule of thumb**: if you need `atlas.New()` to use it, it's a **Pillar**. If you can use it in any Go project, it's an **Artifact**. If it's always there without importing anything extra, it's **Aether**.

```
atlas/              The Titan — framework core
  *.go              config, server, lifecycle, middleware, Pillar interface
aether/             The divine air — built-in essentials (always available)
  ├── errors        Structured error codes → HTTP status mapping
  ├── i18n          Internationalization with Accept-Language detection
  ├── log           Structured logging (slog-based)
  ├── pagination    Page/size binding and response
  ├── response      Unified JSON API responses
  └── validate      Request binding with validation
pillar/             The columns — pluggable infrastructure (opt-in via Pillar())
  ├── auth          JWT authentication (rotation, replay detection, revocation)
  ├── cache         Redis cache + distributed locks
  ├── database      GORM (MySQL/PostgreSQL, multiple named connections)
  ├── email         Email sending (SMTP, Tencent Cloud SES) [sub-module]
  ├── httpclient    Production-ready HTTP client
  ├── oauth         OAuth2 providers
  ├── ratelimit     Distributed Redis rate limiter
  ├── scheduler     Distributed cron scheduler
  ├── serviceclient Typed inter-service RPC
  ├── sms           SMS sending (Tencent Cloud) [sub-module]
  ├── snowflake     Distributed Snowflake worker-ID allocator with lease
  ├── storage       Object storage (S3/COS/OSS/TOS) [sub-module]
  └── telemetry     OpenTelemetry tracing + metrics (unified Resource, OTLP + Prometheus)
artifact/           Divine tools — standalone utilities (zero framework dependency)
  ├── crypto        Password hashing, AES-GCM encryption
  ├── id            UUID, NanoID, ShortID, NumericID, Snowflake
  └── jsonutil      JSON helpers
```

### Pillar Pattern

Pillars are **opt-in infrastructure modules** — think of them as plugins with a managed lifecycle. Atlas initializes them at startup and shuts them down gracefully on exit.

Every Pillar follows the same two-step pattern: **register → retrieve**.

```go
import (
    "github.com/shiliu-ai/go-atlas/atlas"
    "github.com/shiliu-ai/go-atlas/pillar/auth"       // ← Pillar package
    "github.com/shiliu-ai/go-atlas/pillar/database"
    "github.com/shiliu-ai/go-atlas/pillar/cache"
)

// Step 1 — Register: tell Atlas which Pillars you need.
//   Each xxx.Pillar() returns an atlas.Option that registers the module.
a := atlas.New("my-service",
    auth.Pillar(),        // registers JWT auth
    database.Pillar(),    // registers GORM database manager
    cache.Pillar(),       // registers Redis cache
)

// Step 2 — Retrieve: get the initialized instance via xxx.Of(a).
//   This is type-safe — you get the concrete type, not an interface.
jwt   := auth.Of(a)       // *auth.JWT
dbm   := database.Of(a)   // *database.Manager
redis := cache.Of(a)      // *cache.RedisCache
```

Under the hood, all Pillars implement the `atlas.Pillar` interface:

```go
type Pillar interface {
    Name() string
    Init(core *Core) error        // called at startup
    Stop(ctx context.Context) error // called at shutdown (reverse order)
}
```

Pillars can optionally implement `Starter` (background goroutines), `HealthChecker` (concurrent `/healthz` probes), `PreMiddlewareProvider` / `MiddlewareProvider` (auto-injected middleware), `RouteProvider` (extra routes like `/metrics`), or `RateLimiterProvider` (e.g. `ratelimit.Pillar()`).

For explicit error handling at boot (instead of panicking) use `atlas.NewE(...)`. Lightweight background workers and shutdown hooks can be attached directly via `a.OnStart(fn)` / `a.OnStop(fn)` (or `atlas.WithOnStart` / `atlas.WithOnStop`). Pillars can share connections via `cache.Pillar()` + `WithSharedRedis()` (supported by `auth`, `snowflake`, and `ratelimit`).

## Configuration

Atlas uses [Viper](https://github.com/spf13/viper) under the hood. Drop a `config.yaml` alongside your binary:

```yaml
server:
  port: 8080
  name: "my-service"
  mode: "release"           # debug | release | test
  read_timeout: 30s
  write_timeout: 30s
  shutdown_timeout: 10s

log:
  level: "info"             # debug | info | warn | error
  format: "text"            # text (default) | json

i18n:
  default: "en"             # default language tag, e.g. "en", "zh-Hans"

auth:
  secret: "change-me-openssl-rand-base64-48"  # HS256 shared secret, minimum 32 bytes
  issuer: "my-service"            # stamped on tokens this service signs
  audience: ["my-service"]        # ditto
  valid_issuers: ["my-service"]   # accepted on tokens this service verifies
  valid_audiences: ["my-service"] # ditto
  access_expire: 15m
  refresh_expire: 168h      # sliding, renewed on each rotation
  refresh_absolute_expire: 720h  # hard cap on one login; -1 disables
  leeway: 30s               # tolerated clock drift
  refresh_reuse_grace: 30s  # reuse of a spent refresh token within this window gets a new pair instead of revoking (0 = strict)
  # signing_method: "HS256" # RS256/ES256/EdDSA when tokens cross services
  # private_key: "/etc/atlas/jwt-key.pem"
  # public_key: "/etc/atlas/jwt-pub.pem"
  # key_id: "v2"            # "kid" header, required once keys: is used
  # keys:                   # verification-only keys, for rotation
  #   - id: "v1"
  #     secret: "the-previous-secret-at-least-32-bytes"
  # disable_revocation_check: false
  # revocation_fail_open: false

databases:
  default:
    driver: "mysql"         # mysql | postgres
    dsn: "user:pass@tcp(127.0.0.1:3306)/mydb?charset=utf8mb4&parseTime=True"
    max_open_conns: 50
    max_idle_conns: 10
    max_lifetime: 1h
    log_level: "info"
  # readonly:
  #   driver: "mysql"
  #   dsn: "user:pass@tcp(127.0.0.1:3307)/mydb?charset=utf8mb4&parseTime=True"

redis:
  addr: "127.0.0.1:6379"

storages:
  default:
    driver: "s3"            # s3 | cos | oss | tos
    s3:
      endpoint: "https://s3.amazonaws.com"
      region: "us-east-1"
      bucket: "my-bucket"
      access_key_id: ""
      secret_access_key: ""
  # backup:
  #   driver: "cos"
  #   cos:
  #     bucket_url: "https://<bucket>-<appid>.cos.<region>.myqcloud.com"

# SMS (Tencent Cloud)
sms:
  default:
    driver: "tencentcloud"
    tencent:
      secret_id: ""         # override via APP_SMS_DEFAULT_TENCENT_SECRET_ID
      secret_key: ""        # override via APP_SMS_DEFAULT_TENCENT_SECRET_KEY
      app_id: "1400000000"
      sign: "YourAppName"
      region: "ap-guangzhou"

telemetry:
  enabled: true
  resource:
    environment: "production"
  otlp:
    enabled: true
    endpoint: "localhost:4318"
    protocol: "http"
    insecure: true
  prometheus:
    enabled: true
    path: "/metrics"
  traces:
    enabled: true
    sample_rate: 1.0
  metrics:
    enabled: true
    runtime: true
    http: true
    cardinality_limit: 2000
    exemplars: true

httpclient:
  timeout: 5s
  max_retries: 2
  retry_wait: 500ms
  # ssrf_guard: false             # enable for untrusted/user-supplied URLs or webhooks
  # ssrf_allowed_cidrs: []        # optional CIDR/IP allowlist when ssrf_guard is true

services:
  user-service:
    base_url: "http://user-service:8080/user-service"
    timeout: 5s             # override global httpclient timeout
    max_retries: 3          # override global httpclient retries

middleware:
  cors:
    allow_origins: ["*"]
    allow_methods: ["GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"]
    allow_headers: ["Origin", "Content-Type", "Authorization", "X-Request-ID"]
    # allow_credentials: false  # requires explicit allow_origins (cannot combine with "*")
    # expose_headers: []
    max_age: 86400
  rate_limit:
    rate: 100
    window: 1m
```

All sections are optional. Pillars read their own config section during `Init()` — misconfiguration triggers a fail-fast panic at startup.

Environment variables are supported in two ways:
- Direct overrides with the `APP_` prefix (configurable via `WithEnvPrefix`), even when a config file or section is absent: `APP_SERVER_PORT=9090`, `APP_REDIS_ADDR=127.0.0.1:6379`.
- Braced interpolation inside YAML files: `${VAR}`, `${VAR:-default}`, and `${VAR-default}` (use `$${VAR}` for a literal `${VAR}`; bare `$VAR` tokens are left untouched so passwords and hashes are never corrupted).

Unrecognized keys inside decoded config sections emit a structured `WARN` log by default (or fail fast with `atlas.ErrUnusedConfigKey` when `atlas.WithStrictConfig()` is passed).

## Features

### Authentication

JWT auth with access/refresh token pairs, refresh-token rotation with
replay detection, and revocation. HS256/384/512, RS256/384/512,
PS256/384/512, ES256/384/512 and EdDSA signing, with `kid`-based key
rotation.

```yaml
auth:
  secret: "..."
  store:
    driver: "redis"        # redis | memory | none (default)
    addr: "127.0.0.1:6379"
```

```go
// The Store is what enables rotation, replay detection and revocation.
// Without one the Pillar issues and validates tokens statelessly.
a := atlas.New("my-service", auth.Pillar())

jwt := auth.Of(a)

// Start a session
pair, err := jwt.GeneratePair(ctx, userID, map[string]any{"role": "admin"})

// Protect routes
a.Route(func(r *gin.RouterGroup) {
    authorized := r.Group("/api", jwt.Middleware())

    // Extract claims
    authorized.GET("/me", func(c *gin.Context) {
        claims := auth.ClaimsFromContext(c.Request.Context())
        response.OK(c, gin.H{"user_id": claims.UserID})
    })
})
```

**Refresh rotation.** `Refresh` spends the presented refresh token and
returns a new pair, following RFC 9700 (OAuth 2.0 Security BCP):

```go
pair, err := jwt.Refresh(ctx, presentedRefreshToken)
```

Presenting a spent token is read as a compromise, not a retry — the whole
token family is revoked and every party re-authenticates, which is what
limits the damage when a refresh token is stolen. `Refresh` returns
`ErrRefreshReused` in that case.

That makes the client contract strict, and worth stating explicitly to
whoever writes the client: persist the new pair before acting on it, treat
any refresh failure as "re-authenticate" rather than "retry with the old
token", and serialize concurrent refreshes. A retry after a lost response
is indistinguishable from a replay and ends the session either way.

**Re-checking user state.** By default the metadata captured at login
rides along through every rotation, so a demoted or suspended user keeps
minting access tokens with their old privileges. Register a loader to
re-read it:

```go
auth.Pillar(
    auth.WithClaimsLoader(func(ctx context.Context, userID string) (map[string]any, error) {
        u, err := users.Load(ctx, userID)   // returning an error aborts the refresh
        if err != nil {
            return nil, err
        }
        return map[string]any{"role": u.Role}, nil
    }),
)
```

**Per-client session lifetimes.** A browser is a shared surface someone
else may sit down at, so its session is short. A CLI or connector is a
deliberate per-machine grant kept in the OS keychain, installed once and
expected to keep working. Give each client its own window:

```yaml
auth:
  refresh_expire: 168h            # browsers: 7 days
  refresh_absolute_expire: 720h   # 30 days
  clients:
    - id: "acme-cli"
      refresh_expire: 2160h            # 90 days
      refresh_absolute_expire: 2160h
```

```go
jwt.GeneratePair(ctx, userID, metadata, auth.WithClient("acme-cli"))
```

The client id is recorded with the refresh token, so every later rotation
through `Refresh` resolves the same policy — pass `WithClient` at login
and the window cannot silently collapse to the default one on the first
rotation. Unset fields inherit the top-level values, an unregistered id is
an error rather than a quiet fall back to the defaults, and a window
longer than the cap it would *inherit* is rejected at startup instead of
being silently truncated to it.

Long sessions are mainstream — Keycloak, Auth0, Okta and Cognito all hang
lifetimes off the registered client — but RFC 9700 asks that a public
client's refresh token be rotated with replay detection or
sender-constrained. Configure a Store before leaning on a months-long
window, so the grant can be listed and revoked rather than merely waited
out.

**Revocation.** Access tokens are self-contained, so revocation needs the
Store. With one configured, the middleware checks every request:

```go
jwt.Logout(ctx, refreshToken)     // end this session
jwt.RevokeSession(ctx, sessionID) // end one session by its "sid" claim
jwt.RevokeAll(ctx, userID)        // sign out everywhere (password change)
```

That costs one Store round trip per request; set
`disable_revocation_check: true` to trade those guarantees away. A Store
outage rejects requests by default — set `revocation_fail_open: true` to
prefer availability instead.

Already have the `cache` Pillar registered or a Redis client open? Share
its pool instead of dialling a second one: `auth.Pillar(auth.WithSharedRedis())`
(with `cache.Pillar()` registered earlier in `atlas.New`) or
`auth.Pillar(auth.WithRedisClient(rdb))`. Any other backing store — a
database table, a fake in tests — goes in through `auth.WithStore`.

**Who signed it, who it is for.** `iss` and `aud` each mean two different
things depending on which side of the token you are on, so each gets two
fields. `issuer` and `audience` are stamped on the tokens this service
signs. `valid_issuers` and `valid_audiences` are what it requires of the
tokens it verifies. Neither falls back to the other.

```yaml
# The service that mints tokens, and also verifies its own:
auth:
  issuer: "auth-service"
  valid_issuers: ["auth-service"]

# A service that only verifies auth-service's tokens:
auth:
  valid_issuers: ["auth-service"]   # issuer stays empty: it signs nothing
```

`valid_issuers` is a list so an issuer can be renamed without an outage —
accept both names, cut over, drop the old one. A token whose `iss` is
absent or unlisted is rejected; leave the list empty to accept any issuer.
`valid_audiences` works the same way and matters most when several
services share signing material: without it a token minted for one is
valid at all of them.

Setting `issuer` without `valid_issuers` is a startup error rather than a
guess, and likewise for `audience`. The two readings of a single field
differ by whether the service accepts anything at all, and the wrong one
is silent until deploy day.

**Signing keys.** `HS256` is a shared secret: every service that can verify
a token can also mint one. Once tokens cross a service boundary, sign with
an asymmetric method and give the verifiers only the public half:

```yaml
auth:
  signing_method: "ES256"
  private_key: "/etc/atlas/jwt-key.pem"   # issuing service
  # public_key: "/etc/atlas/jwt-pub.pem"  # verifying services, cannot sign
  key_id: "v2"
  keys:                                   # accept the previous key while it drains
    - id: "v1"
      public_key: "/etc/atlas/jwt-pub-v1.pem"
```

An entry in `keys` inherits `signing_method` unless it sets its own, so
migrating off a shared secret means naming it:

```yaml
auth:
  signing_method: "ES256"
  private_key: "/etc/atlas/jwt-key.pem"
  key_id: "v2"
  keys:
    - id: "v1"
      method: "HS256"                     # the algorithm the old key used
      secret: "the-previous-secret-at-least-32-bytes"
```

Key material is checked at startup, not at the first request: HMAC secrets
must be at least 32 bytes, RSA keys at least 2048 bits (RFC 7518 §3.3),
and an ECDSA key must be on the curve its algorithm names — `ES256`
wants P-256, `ES384` P-384, `ES512` P-521.

To rotate without logging anyone out: add the new key as the active one
with a fresh `key_id`, move the old key into `keys`, and drop it once
`refresh_expire` has elapsed.

That draining period applies to a *scheduled* rotation. If you are rotating
because the key leaked, do not put it in `keys` at all — anything that can
verify with a key can forge with it, so the old key goes immediately and
the forced re-login is the whole point.

> **Upgrading.** This release breaks existing tokens and configuration by
> design. Tokens issued by earlier versions carry no `typ` claim and are
> rejected, so clients re-authenticate once. `GeneratePair` now takes a
> `context.Context`. HS256 secrets shorter than 32 bytes are a startup
> error. `access_expire` now defaults to 15m rather than 2h.
> `jwt.Parse(refreshToken)` followed by `GeneratePair` is replaced by
> `jwt.Refresh`. Undersized RSA keys and mismatched ECDSA curves are
> startup errors too. `issuer` and `audience` no longer decide what a
> service accepts — add `valid_issuers` / `valid_audiences` to say that,
> or the service will not start.
>
> Upgrading one service at a time? Upgrade the **issuer first**. Tokens
> minted here validate on services still running an older version — the
> new `typ`/`sid`/`jti`/`aud` claims are simply ignored by a verifier that
> does not look for them — while the reverse does not hold, since the new
> parser requires `typ`. Issued tokens deliberately carry no `nbf`, so a
> verifier whose clock trails the issuer's does not reject them.

### Database

GORM-based ORM with multiple named connections, lazy (or `eager_init`) initialization, connection pooling, MySQL/PostgreSQL support, automatic OTel client spans (parameterized SQL, capped at 4 KiB), and SQL pool metrics.

```go
a := atlas.New("my-service", database.Pillar())

dbm := database.Of(a)

// Default connection
db, err := dbm.Default()

// Named connection (e.g. read-only replica)
db, err := dbm.Get("readonly")

// Context-aware transaction propagation: returns the active tx in ctx or falls back to db
txDB := database.DB(ctx, db)
roDB := database.NamedDB(ctx, "readonly", db)
```

### Cache

Redis client with unified cache interface (`Get` / `GetFound` / `GetOrLoad` / `Set` / `Del` / `Exists`), singleflight cache-miss coalescing, Redis 6+ ACL `username` and TLS 1.2+ support, distributed locking, automatic OTel command/pipeline spans, and connection pool metrics.

```go
a := atlas.New("my-service",
    cache.Pillar(),
    auth.Pillar(auth.WithSharedRedis()),           // reuse cache's Redis pool
    ratelimit.Pillar(ratelimit.WithSharedRedis()), // distributed rate limiting
)

redis := cache.Of(a)
redis.Set(ctx, "key", "value", 5*time.Minute)
val, found, err := redis.GetFound(ctx, "key")      // distinguishes miss from empty string
val, err = redis.GetOrLoad(ctx, "hot", time.Minute, func(ctx context.Context) (string, error) {
    return loadFromDB(ctx)                         // singleflight coalesces concurrent misses
})

// Distributed lock
l := redis.NewLock("my-lock", 10*time.Second)
acquired, err := l.Acquire(ctx)
defer l.Release(ctx)
ok, err := l.Extend(ctx, 30*time.Second)  // extend TTL
```

### Object Storage

One interface, four cloud providers. Switch backends by changing a config line. Supports multiple named storage instances. Distributed as an independent sub-module (`go get github.com/shiliu-ai/go-atlas/pillar/storage`).

| Driver | Provider |
|--------|----------|
| `s3`   | AWS S3, MinIO, S3-compatible |
| `cos`  | Tencent Cloud COS |
| `oss`  | Alibaba Cloud OSS |
| `tos`  | Volcengine TOS |

```go
a := atlas.New("my-service", storage.Pillar())

stm := storage.Of(a)

// Default storage
store, err := stm.Get("default")
err = store.Put(ctx, "path/to/file.png", reader, size, "image/png")
url, err := store.SignURL(ctx, "path/to/file.png", 15*time.Minute)

// Named storage
store, err := stm.Get("backup")
```

### SMS

Unified SMS sending with multi-provider support (Tencent Cloud); named instances for multi-tenant/OEM scenarios. Distributed as an independent sub-module (`go get github.com/shiliu-ai/go-atlas/pillar/sms`).

```go
a := atlas.New("my-service", sms.Pillar())

smsMgr := sms.Of(a)
s, err := smsMgr.Default()
err = s.Send(ctx, &sms.SendRequest{
    Phone:      "+8613800138000",
    TemplateID: "123456",
    Params:     []string{"1234", "5"},
})
```

### Inter-Service Communication

Typed HTTP clients for calling other atlas-based services. Automatically unwraps the standard `R{code, message, data}` response envelope (including non-2xx error bodies), shares a single connection pool across services, forwards request headers (`Authorization`, `X-Request-ID`, `Accept-Language`, plus custom headers via `WithForwardHeaders`; opt out per service with `forward_auth: false`), and supports per-service timeout/retry overrides.

```go
a := atlas.New("my-service",
    httpclient.Pillar(),
    serviceclient.Pillar(),
)

svcm := serviceclient.Of(a)
userSvc := svcm.MustGet("user-service")

// Typed call — response.data is unmarshalled into the target
var user User
err := serviceclient.Get(ctx, userSvc, "/v1/users/123", &user)

// With query parameters
var users []User
err := serviceclient.Get(ctx, userSvc, "/v1/users", &users,
    serviceclient.WithQuery(url.Values{"page": {"1"}, "size": {"20"}}),
)

// POST with body
var created User
err := serviceclient.Post(ctx, userSvc, "/v1/users", createReq, &created)
```

### HTTP Client

Production-ready HTTP client with idempotent retries, exponential backoff, RFC 9110 `Retry-After` support on `429`/`503`, response-body size cap (`max_response_body_bytes`, default 10 MiB), optional dial-time SSRF guard (`ssrf_guard: true` or `httpclient.WithSSRFGuard()`, rejecting private/loopback/IMDS/CGNAT IPs post-DNS and non-http(s) schemes/redirects), redacted URL logging/tracing, OTel client spans & duration metrics, and trace propagation.

```go
a := atlas.New("my-service", httpclient.Pillar())

hc := httpclient.Of(a)
resp, err := hc.Get(ctx, "https://api.example.com/data")
body := resp.String()

resp, err := hc.PostJSON(ctx, url, payload)
resp, err := hc.PutJSON(ctx, url, payload)
resp, err := hc.Delete(ctx, url)
```

### ID Generation

Multiple strategies for different needs (standalone utilities, no Pillar needed):

```go
id.UUID()                       // "550e8400-e29b-41d4-a716-446655440000" (UUIDv4)
id.UUIDv7()                     // "0195a3f1-7c2a-7000-8b1e-..." (RFC 9562 time-ordered)
id.NanoID()                     // "V1StGXR8_Z5jdHi6B-myT"
id.ShortID()                    // "0h7a8sK2x9pL3mN1"
id.NumericID()                  // 1711929600001230001

sf, _ := id.NewSnowflake(1)
sf.MustGenerate()               // 182439823049723904
```

### Structured Errors

Code-based errors that map cleanly to HTTP status codes. Supports i18n message keys.

```go
errors.New(errors.CodeNotFound, "user not found")
errors.NewT(errors.CodeNotFound, "error.user_not_found")  // i18n key
errors.Wrap(errors.CodeInternal, "database query failed", err)

// Predefined sentinel errors
errors.ErrNotFound          // 404
errors.ErrUnauthorized      // 401
errors.ErrBadRequest        // 400

// Fluent API
errors.ErrNotFound.WithMessage("user not found")
errors.ErrNotFound.WithMsgKey("error.user_not_found")
errors.ErrBadRequest.WithReason("CODE_EXPIRED")                    // precise errors.Is matching
errors.ErrBadRequest.WithDetails(map[string]any{"field": "email"}) // serialized to R.Data

// In handlers
response.Fail(c, errors.CodeBadRequest, "invalid email format")
response.FailT(c, errors.CodeBadRequest, "error.invalid_email")  // i18n
response.Err(c, err)  // auto-detect *errors.Error
```

### Request Validation

Bind and validate in one step with localized, sanitized error messages (using `json`/`form`/`uri` wire field names, never leaking Go struct internals) and structured `[]validate.FieldError` details in `R.Data`:

```go
type CreateUserReq struct {
    Email string `json:"email" binding:"required,email"`
    Name  string `json:"name"  binding:"required,min=2,max=50"`
}

var req CreateUserReq
if !validate.BindJSON(c, &req) {
    return // error response already sent
}
```

### Unified Response Format

Consistent JSON responses across your entire API:

```go
response.OK(c, data)
// {"code": 0, "message": "ok", "data": {...}, "trace_id": "..."}

response.Fail(c, errors.CodeNotFound, "user not found")
// {"code": 404, "message": "user not found", "trace_id": "..."}

response.Err(c, err)        // derive response from *errors.Error
response.AbortErr(c, err)   // same as Err but aborts middleware chain

// Server-Sent Events (auto-clears server.write_timeout & proxy buffering)
sse, _ := response.NewSSE(c)
_ = sse.Send("token", gin.H{"delta": "hello"})
```

### Pagination

Type-safe generic `pagination.Response[T]` normalizes `nil` slices to `[]` so JSON clients always receive an array:

```go
authorized.GET("/users", func(c *gin.Context) {
    pg := pagination.FromContext(c)   // auto-bind ?page=1&size=20
    users, total := fetchUsers(pg.Offset(), pg.Size)
    response.OK(c, pagination.NewResponse(users, total, pg))
})
```

### Internationalization (i18n)

Built-in i18n support with per-request locale detection via `Accept-Language` header.

```go
// Register custom translations
bundle := a.I18nBundle()
bundle.Register(language.English, map[string]string{
    "error.user_not_found": "User not found",
})
bundle.Register(language.SimplifiedChinese, map[string]string{
    "error.user_not_found": "用户不存在",
})

// Use i18n in responses
response.FailT(c, errors.CodeNotFound, "error.user_not_found")
```

### Cryptography

Standalone utilities, no Pillar needed:

```go
// Password hashing (bcrypt)
hash, _ := crypto.HashPassword("secret")
ok := crypto.CheckPassword(hash, "secret")

// AES-GCM encryption
cipher, _ := crypto.NewAES(key)
encrypted, _ := cipher.EncryptString("sensitive data")
decrypted, _ := cipher.DecryptString(encrypted)
```

### OAuth2

```go
a := atlas.New("my-service", oauth.Pillar())

oauthMgr := oauth.Of(a)
github := oauthMgr.MustGet("github")
url := github.AuthCodeURL("state-token")
```

### Custom Configuration

Use `a.Unmarshal()` to read custom config sections from the same config file:

```go
type BusinessConfig struct {
    MaxItems int    `mapstructure:"max_items"`
    Region   string `mapstructure:"region"`
}

var bizCfg BusinessConfig
if err := a.Unmarshal("business", &bizCfg); err != nil {
    panic(err)
}
```

## Middleware

Atlas registers these middleware by default:

| Middleware | Description |
|------------|-------------|
| **Recovery** | Catches panics, logs stack traces, returns 500 |
| **Request ID** | Generates/propagates `X-Request-ID` header |
| **I18n** | Detects locale from `Accept-Language` header |
| **Logging** | Structured request logs with latency, status, path |
| **CORS** | Configurable cross-origin resource sharing |
| **Rate Limit** | Fixed-window rate limiter with `X-RateLimit-*` & RFC 9110 `Retry-After` headers (local or distributed via `ratelimit.Pillar()`, plus per-route `rl.Middleware(...)`) |
| **Max Body Bytes** | Optional request body size cap via `server.max_body_bytes` or route-level `atlas.MaxBodyBytes(limit)` |

Pillars that implement `PreMiddlewareProvider` (e.g. telemetry) wrap the core request pipeline right after Recovery so access logs carry `trace_id`/`span_id` and rejected requests are recorded in HTTP metrics. Pillars that implement `MiddlewareProvider` (e.g. serviceclient) inject their middleware between core defaults and user middleware.

Logging is context-aware — trace IDs and request IDs flow through automatically.

Disable all defaults with `WithoutDefaultMiddleware()`, or add custom middleware with `WithMiddleware(...)`.

## Observability

Register the telemetry Pillar for unified OpenTelemetry tracing and metrics:

```go
a := atlas.New("my-service", telemetry.Pillar())

t := telemetry.Of(a)
tracer := t.Tracer("billing")
meter  := t.Meter("billing")
```

One Pillar, one shared `Resource`, one OTLP connection. Traces and metrics are emitted in lockstep; histogram buckets carry the active `trace_id` as exemplars so you can jump from a P99 spike straight to the slow request.

```yaml
telemetry:
  enabled: true
  resource:
    environment: "production"
  otlp:
    enabled: true
    endpoint: "localhost:4318"
    protocol: "http"
    insecure: true
  prometheus:
    enabled: true                 # exposes /metrics on the service base path
    path: "/metrics"
  traces:
    enabled: true
    sample_rate: 1.0
  metrics:
    enabled: true
    runtime: true                 # Go runtime: GC, goroutines, heap
    http: true                    # auto HTTP RED (semconv-compliant)
    cardinality_limit: 2000       # hard cap on attribute combinations
    exemplars: true               # metric → trace correlation
```

HTTP RED metrics follow OTel semconv (`http.server.request.duration`, `http.server.active_requests`) with `http.route` set from gin's matched template so labels stay bounded. End-to-end spans and metrics also cover outbound HTTP (`httpclient` / `serviceclient`), GORM SQL queries + DB connection pools (`database`), Redis commands/pipelines + pool stats (`cache`), object storage / SMS / email / OAuth2 exchanges (`storage`, `sms`, `email`, `oauth`), and scheduled cron jobs (`scheduler` runs & duration); every API response includes `trace_id` for end-to-end debugging.

For extension points (custom Views, extra Resource attributes, shared Prometheus registry, opt-out of OTel globals) see [`pillar/telemetry/README.md`](pillar/telemetry/README.md).

## Example

See [example/main.go](example/main.go) for a complete working example with auth, pagination, inter-service calls, proxying, and ID generation.

## License

MIT
