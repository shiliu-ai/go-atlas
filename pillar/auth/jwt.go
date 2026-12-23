package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/log"
)

// Token type values carried in the "typ" claim. Access and refresh tokens
// are otherwise structurally identical, so without this claim a refresh
// token — which lives orders of magnitude longer — would be accepted by
// the auth middleware as a bearer credential. Parsing is always
// type-scoped: ParseAccess rejects refresh tokens and vice versa.
const (
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"
)

// Package-level sentinel errors. All map to HTTP 401 via aether/response.
// Callers that need to differentiate token failure reasons (expired vs
// bad signature vs malformed) can do errors.Is against the jwt/v5 package
// sentinels (jwt.ErrTokenExpired etc.) — they are preserved in the cause
// chain.
var (
	ErrTokenMissing   = aerrors.New(aerrors.CodeUnauthorized, "missing authorization token").WithReason("TOKEN_MISSING")
	ErrTokenInvalid   = aerrors.New(aerrors.CodeUnauthorized, "invalid or expired token").WithReason("TOKEN_INVALID")
	ErrTokenWrongType = aerrors.New(aerrors.CodeUnauthorized, "token is not valid for this operation").WithReason("TOKEN_WRONG_TYPE")
	// ErrNoSigningKey means this instance holds only verification material.
	// A service configured with a public key alone validates tokens minted
	// elsewhere and cannot issue its own — which is the point of using an
	// asymmetric algorithm in the first place.
	ErrNoSigningKey = aerrors.New(aerrors.CodeInternal, "auth: no private key configured, this instance can only verify tokens").WithReason("NO_SIGNING_KEY")
)

// Config holds JWT configuration.
type Config struct {
	// Issuer is stamped as the "iss" claim on tokens this service signs.
	// It says nothing about what this service accepts — see ValidIssuers.
	Issuer string `mapstructure:"issuer"`
	// ValidIssuers lists the issuers this service accepts on the tokens it
	// verifies. A token whose "iss" is absent or unlisted is rejected;
	// leave it empty to accept any issuer.
	//
	// A service that signs and verifies its own tokens repeats its own
	// Issuer here. One that only verifies another service's tokens leaves
	// Issuer empty and names that service instead.
	//
	// It is a list so an issuer can be renamed without an outage: accept
	// both names, cut over, then drop the old one.
	ValidIssuers []string `mapstructure:"valid_issuers"`
	// Audience is stamped as the "aud" claim on tokens this service signs,
	// naming the services meant to accept them.
	Audience []string `mapstructure:"audience"`
	// ValidAudiences lists the audiences this service answers to. A token
	// must carry at least one of them in "aud" to be accepted; a token
	// with no "aud" at all is rejected. Leave it empty to accept any.
	//
	// Set it whenever more than one service shares signing material:
	// without it, a token minted for one of them is valid at every other,
	// and any of them can mint a token for all of them.
	ValidAudiences []string `mapstructure:"valid_audiences"`

	// AccessExpire is the access token lifetime. Defaults to 15m. Access
	// tokens are the credential presented on every request; keep the
	// window short, because without a Store there is no way to retract one.
	AccessExpire time.Duration `mapstructure:"access_expire"`
	// RefreshExpire is the refresh token lifetime, refreshed on each
	// rotation. Defaults to 168h (7 days).
	RefreshExpire time.Duration `mapstructure:"refresh_expire"`
	// RefreshAbsoluteExpire caps the total lifetime of one login session
	// regardless of how often its refresh token is rotated, so a session
	// cannot slide forward forever. Defaults to 720h (30 days); set to a
	// negative value to disable the cap.
	RefreshAbsoluteExpire time.Duration `mapstructure:"refresh_absolute_expire"`
	// Leeway absorbs clock drift between the signing and verifying hosts
	// when validating exp/nbf/iat. Defaults to 30s.
	Leeway time.Duration `mapstructure:"leeway"`
	// RefreshReuseGrace is how long after a refresh token was first spent
	// a second presentation of it is still answered with a fresh pair
	// instead of revoking the session. Defaults to 0 (strict: any reuse
	// revokes).
	//
	// Strict rotation punishes honest clients: two browser tabs refreshing
	// at once, or a response lost in flight and retried, look exactly like
	// a replay and log the user out. A short window — identity providers
	// typically offer 0–60s, 30s being common — absorbs those races while
	// a token replayed any later still takes the whole family down. The
	// window needs the Store to report UsedAt on reuse; one that does not
	// gets no grace regardless of this setting. Capped at 5m.
	RefreshReuseGrace time.Duration `mapstructure:"refresh_reuse_grace"`

	// SigningMethod is the JWA algorithm: HS256 (default), HS384, HS512,
	// RS256/384/512, PS256/384/512, ES256/384/512 or EdDSA. Prefer an
	// asymmetric method when tokens cross a service boundary — with HS*
	// every service that verifies a token also holds the key to mint one.
	SigningMethod string `mapstructure:"signing_method"`
	// Secret is the shared secret for the HS* methods. Must be at least
	// 32 bytes.
	Secret string `mapstructure:"secret"`
	// PrivateKey is the PEM-encoded signing key for asymmetric methods,
	// inline or as a file path.
	PrivateKey string `mapstructure:"private_key"`
	// PublicKey is the PEM-encoded verification key for asymmetric
	// methods. Optional when PrivateKey is set. A service that only
	// verifies tokens configures this alone and cannot mint tokens.
	PublicKey string `mapstructure:"public_key"`
	// KeyID is the "kid" header stamped on issued tokens.
	KeyID string `mapstructure:"key_id"`
	// Clients gives named clients session lifetimes of their own, selected
	// at issue time with WithClient. Use it when one deployment serves
	// surfaces that deserve different windows — a browser session measured
	// in days alongside a CLI or connector grant measured in months.
	// Unset fields on a client inherit the values above.
	Clients []ClientConfig `mapstructure:"clients"`

	// Keys lists additional verification-only keys, each identified by its
	// id. Rotating without logging everyone out means: move the current
	// key into this list, install the new key as the active one, and drop
	// the old entry once RefreshExpire has elapsed.
	//
	// That draining period is for a scheduled rotation. A key that is
	// being replaced because it leaked must not be listed here at all —
	// anything that can verify with it can also forge with it, so the old
	// key goes immediately and the resulting re-login is the point.
	Keys []KeyConfig `mapstructure:"keys"`

	// Store configures the built-in refresh-token store. Leave the driver
	// empty and the Pillar runs stateless: no rotation, no replay
	// detection, no revocation. WithStore and WithRedisClient override it.
	Store StoreConfig `mapstructure:"store"`

	// HeaderName reads the token from a custom header, e.g.
	// "X-Authorization-Token". Defaults to "Authorization". An optional
	// "Bearer " prefix is stripped either way.
	HeaderName string `mapstructure:"header_name"`
	// DisableRevocationCheck skips the per-request Store lookup that the
	// auth middleware uses to honour logout and "sign out everywhere".
	// Defaults to false. Turning it on trades those guarantees for one
	// fewer round trip per request: a revoked session then stays usable
	// until its access token expires.
	DisableRevocationCheck bool `mapstructure:"disable_revocation_check"`
	// RevocationFailOpen lets requests through when the Store cannot be
	// reached to check revocation. Defaults to false: a Store outage
	// rejects requests rather than silently honouring revoked tokens.
	RevocationFailOpen bool `mapstructure:"revocation_fail_open"`
}

// Claims extends jwt.RegisteredClaims with a custom UserID and optional metadata.
//
// Metadata is serialized into the token payload, which is base64-encoded
// and signed — not encrypted. Anyone holding the token can read it. Keep
// it to non-sensitive routing data (role, tenant) and keep it small; the
// token travels in a request header on every call.
type Claims struct {
	UserID string `json:"uid"`
	// TokenType is "access" or "refresh".
	TokenType string `json:"typ"`
	// SessionID identifies the login this token belongs to — the refresh
	// token family id, carried on the access token too so a revoked
	// session can be recognized on an ordinary request. Empty on tokens
	// minted by GenerateAccess, which have no session.
	SessionID string         `json:"sid,omitempty"`
	Metadata  map[string]any `json:"meta,omitempty"`
	jwt.RegisteredClaims
}

// JWT provides token signing, parsing and refresh-token lifecycle.
type JWT struct {
	cfg         Config
	keys        *keyring
	policies    *policySet
	store       Store
	redisClient *redis.Client
	sharedRedis bool
	ownedClient *redis.Client
	loader      ClaimsLoader
	logger      log.Logger
}

// TokenPair holds an access token and a refresh token.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// ExpiresAt is the access token expiry, in Unix seconds.
	ExpiresAt int64 `json:"expires_at"`
	// RefreshExpiresAt is the refresh token expiry, in Unix seconds.
	RefreshExpiresAt int64 `json:"refresh_expires_at"`
}

// GeneratePair starts a new session: it creates an access token and the
// first refresh token of a new token family, recording the refresh token
// with the Store when one is configured.
//
// Every rotation of that refresh token stays in the same family, which is
// what lets a replayed token take the whole session down — see Refresh.
//
// Pass WithClient to issue the session under a client's own lifetimes
// from auth.clients; without it the top-level defaults apply.
func (j *JWT) GeneratePair(ctx context.Context, userID string, metadata map[string]any, opts ...IssueOption) (*TokenPair, error) {
	if userID == "" {
		return nil, fmt.Errorf("auth: userID is required")
	}
	var o issueOptions
	for _, opt := range opts {
		opt(&o)
	}
	policy, err := j.policies.resolve(o)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return j.issuePair(ctx, userID, metadata, policy, uuid.NewString(), now, now)
}

// GenerateAccess creates a single access token. It records no server-side
// state, so the resulting token cannot be revoked before it expires — use
// it for short-lived machine-to-machine credentials, not for user sessions.
func (j *JWT) GenerateAccess(userID string, metadata map[string]any) (string, error) {
	if userID == "" {
		return "", fmt.Errorf("auth: userID is required")
	}
	now := time.Now()
	return j.signToken(userID, metadata, TokenTypeAccess, "", uuid.NewString(), now, now.Add(j.cfg.AccessExpire))
}

// ParseAccess validates an access token. Refresh tokens are rejected.
func (j *JWT) ParseAccess(tokenStr string) (*Claims, error) {
	return j.parse(tokenStr, TokenTypeAccess)
}

// ParseRefresh validates a refresh token. Access tokens are rejected.
//
// A valid signature is not enough to accept a refresh token: it may have
// been rotated away or revoked. Use Refresh, which additionally consults
// the Store.
func (j *JWT) ParseRefresh(tokenStr string) (*Claims, error) {
	return j.parse(tokenStr, TokenTypeRefresh)
}

// Parse validates a token of either type and returns its claims. Callers
// must inspect Claims.TokenType themselves; prefer ParseAccess or
// ParseRefresh, which do it for you.
//
// All validation failures (expired, bad signature, malformed, wrong
// issuer or audience, missing exp, wrong claim shape) are returned as
// aerrors.CodeUnauthorized so aether/response maps them to HTTP 401. The
// underlying jwt/v5 sentinel is preserved via errors.Is — e.g.
// errors.Is(err, jwt.ErrTokenExpired) still works — while the message
// returned to the client stays generic so validation details do not leak.
func (j *JWT) Parse(tokenStr string) (*Claims, error) {
	return j.parse(tokenStr, "")
}

// parse verifies the signature and every registered claim, then enforces
// the token type. want == "" accepts either type.
//
// WithValidMethods pins verification to the configured algorithms, which
// is what stops an attacker re-signing a token with "none" or, on an
// RS256 deployment, with HS256 keyed by the freely available public key.
// WithExpirationRequired enforces that the exp claim is present; it also
// rejects any token that predates the standard claim shape (e.g. legacy
// {"uid","expire"} tokens from before v0.4.0). The typ check below is the
// same story for tokens issued before typ existed: they carry no type, so
// they are rejected and those clients re-authenticate.
func (j *JWT) parse(tokenStr string, want string) (*Claims, error) {
	opts := []jwt.ParserOption{
		jwt.WithValidMethods(j.keys.algs),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(j.cfg.Leeway),
	}
	if len(j.cfg.ValidAudiences) > 0 {
		opts = append(opts, jwt.WithAudience(j.cfg.ValidAudiences...))
	}

	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, j.keys.keyfunc, opts...)
	if err != nil {
		return nil, ErrTokenInvalid.WithCause(err)
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, ErrTokenInvalid
	}
	// ValidIssuers is checked here rather than by the parser because
	// jwt/v5 has no multi-issuer option; the outcome is the parser's, see
	// checkIssuer.
	if err := j.checkIssuer(claims); err != nil {
		return nil, ErrTokenInvalid.WithCause(err)
	}
	if claims.UserID == "" {
		return nil, ErrTokenInvalid
	}
	switch claims.TokenType {
	case TokenTypeAccess, TokenTypeRefresh:
	default:
		return nil, ErrTokenInvalid
	}
	if want != "" && claims.TokenType != want {
		return nil, ErrTokenWrongType
	}
	return claims, nil
}

// issuePair mints an access/refresh pair for one token family under the
// given session policy. familyStart is when the family's first token was
// issued, and bounds the refresh token's expiry via the policy's absolute
// cap no matter how many rotations have happened since.
func (j *JWT) issuePair(
	ctx context.Context,
	userID string,
	metadata map[string]any,
	policy *sessionPolicy,
	familyID string,
	familyStart, now time.Time,
) (*TokenPair, error) {
	accessExpiry := now.Add(j.cfg.AccessExpire)
	accessToken, err := j.signToken(userID, metadata, TokenTypeAccess, familyID, uuid.NewString(), now, accessExpiry)
	if err != nil {
		return nil, fmt.Errorf("auth: generate access token: %w", err)
	}

	refreshExpiry := now.Add(policy.refreshExpire)
	if limit := policy.absoluteExpire; limit > 0 {
		if hard := familyStart.Add(limit); hard.Before(refreshExpiry) {
			refreshExpiry = hard
		}
	}
	if !refreshExpiry.After(now) {
		// The family has outlived RefreshAbsoluteExpire. Rotation stops
		// here and the user re-authenticates.
		return nil, ErrSessionExpired
	}

	refreshJTI := uuid.NewString()
	refreshToken, err := j.signToken(userID, metadata, TokenTypeRefresh, familyID, refreshJTI, now, refreshExpiry)
	if err != nil {
		return nil, fmt.Errorf("auth: generate refresh token: %w", err)
	}

	if j.store != nil {
		rec := RefreshRecord{
			JTI:            refreshJTI,
			FamilyID:       familyID,
			UserID:         userID,
			ClientID:       policy.clientID,
			IssuedAt:       now,
			ExpiresAt:      refreshExpiry,
			FamilyIssuedAt: familyStart,
		}
		if err := j.store.SaveRefresh(ctx, rec); err != nil {
			return nil, fmt.Errorf("auth: save refresh token: %w", err)
		}
	}

	return &TokenPair{
		AccessToken:      accessToken,
		RefreshToken:     refreshToken,
		ExpiresAt:        accessExpiry.Unix(),
		RefreshExpiresAt: refreshExpiry.Unix(),
	}, nil
}

// signToken mints one token.
//
// No "nbf" claim is stamped, deliberately. A token that is valid the
// moment it is issued has nothing to say with nbf that iat and exp do not
// already say, and nbf is compared against the *verifier's* clock: a
// verifier running even slightly behind the issuer reads "not valid yet"
// and rejects a perfectly good token. This package absorbs that with
// Leeway, but a token may well be validated by something that does not —
// an older service during a staged rollout, or another stack entirely —
// and the resulting failure is intermittent and clock-dependent, which is
// the worst kind to diagnose. Tokens that arrive carrying an nbf are
// still validated against it; this is only about what we mint.
func (j *JWT) signToken(
	userID string,
	metadata map[string]any,
	tokenType, sessionID, jti string,
	now, expiry time.Time,
) (string, error) {
	claims := Claims{
		UserID:    userID,
		TokenType: tokenType,
		SessionID: sessionID,
		Metadata:  metadata,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			Issuer:    j.cfg.Issuer,
			Audience:  j.cfg.Audience,
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiry),
		},
	}

	if j.keys.active.sign == nil {
		return "", ErrNoSigningKey
	}

	token := jwt.NewWithClaims(j.keys.active.method, claims)
	if kid := j.keys.active.kid; kid != "" {
		token.Header["kid"] = kid
	}
	return token.SignedString(j.keys.active.sign)
}

// newJWT applies defaults and resolves key material. It fails rather than
// falling back to a weak default: an unusable secret or an unknown
// algorithm is a startup error, not a runtime surprise.
// maxRefreshReuseGrace bounds RefreshReuseGrace. The grace exists for
// clients racing themselves, which resolves within seconds; a window of
// minutes would mostly serve a thief.
const maxRefreshReuseGrace = 5 * time.Minute

func newJWT(cfg Config) (*JWT, error) {
	if cfg.AccessExpire == 0 {
		cfg.AccessExpire = 15 * time.Minute
	}
	if cfg.RefreshExpire == 0 {
		cfg.RefreshExpire = 7 * 24 * time.Hour
	}
	if cfg.RefreshAbsoluteExpire == 0 {
		cfg.RefreshAbsoluteExpire = 30 * 24 * time.Hour
	} else if cfg.RefreshAbsoluteExpire < 0 {
		cfg.RefreshAbsoluteExpire = 0 // explicitly uncapped
	}
	if cfg.Leeway == 0 {
		cfg.Leeway = 30 * time.Second
	}
	// A negative lifetime mints tokens that are already expired, and a
	// negative leeway tightens validation instead of loosening it — both
	// reject every token the service issues, and both are far easier to
	// diagnose here than as a blanket 401 in production.
	if cfg.AccessExpire < 0 {
		return nil, fmt.Errorf("auth: access_expire must be positive, got %s", cfg.AccessExpire)
	}
	if cfg.RefreshExpire < 0 {
		return nil, fmt.Errorf("auth: refresh_expire must be positive, got %s", cfg.RefreshExpire)
	}
	if cfg.Leeway < 0 {
		return nil, fmt.Errorf("auth: leeway must not be negative, got %s", cfg.Leeway)
	}
	if cfg.RefreshReuseGrace < 0 || cfg.RefreshReuseGrace > maxRefreshReuseGrace {
		return nil, fmt.Errorf("auth: refresh_reuse_grace must be between 0 and %s, got %s",
			maxRefreshReuseGrace, cfg.RefreshReuseGrace)
	}
	if cfg.AccessExpire > cfg.RefreshExpire {
		return nil, fmt.Errorf("auth: access_expire (%s) must not exceed refresh_expire (%s)",
			cfg.AccessExpire, cfg.RefreshExpire)
	}

	if err := checkIdentityConfig(cfg); err != nil {
		return nil, err
	}

	keys, err := buildKeyring(cfg)
	if err != nil {
		return nil, err
	}
	policies, err := buildPolicies(cfg)
	if err != nil {
		return nil, err
	}
	return &JWT{cfg: cfg, keys: keys, policies: policies}, nil
}
