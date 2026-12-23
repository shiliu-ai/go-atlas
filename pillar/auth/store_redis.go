package auth

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// storePingTimeout bounds the startup connectivity check.
const storePingTimeout = 5 * time.Second

// defaultKeyPrefix namespaces this Pillar's keys so an auth Store can
// share a Redis database with the cache Pillar.
const defaultKeyPrefix = "atlas:auth:"

// consumeScript atomically flips a refresh record from active to used and
// returns it, preserving the key's remaining TTL.
//
// Atomicity is the whole point: two concurrent refreshes of the same token
// must produce exactly one success and one reuse verdict. A read followed
// by a write from Go could interleave and let both through, which is
// precisely the replay a rotating refresh token is supposed to catch.
//
// The record is kept, flagged, rather than deleted, so a replay can be
// told apart from a token that was never issued — the first means an
// active session is compromised and the family must go, the second is
// just a stale or forged token.
//
// The flagged record inherits the key's remaining TTL, so the "used"
// tombstone lives exactly as long as the token it suppresses — no longer
// (which would leak keys) and no shorter (which would turn a later replay
// into an unrecognized token and skip the family revocation). A key that
// somehow carries no expiry keeps having none, which errs towards holding
// the tombstone rather than dropping it.
//
// ARGV[1] is the "used" flag byte, passed in rather than written into the
// script so it and the Go constant below cannot drift apart.
//
// KEYS[2] records when the token was first consumed (unix milliseconds in
// ARGV[2]) with the same TTL, so a reuse can report how long ago the first
// spend happened — RefreshReuseGrace needs it. It is a separate key so
// tombstones written before it existed still decode; they report no time
// and therefore get no grace.
//
// Returns {status, payload, usedAtMillis} where status is 0 unknown,
// 1 consumed, 2 reused; usedAtMillis is set only for 2.
const consumeScript = `
local v = redis.call('GET', KEYS[1])
if not v then return {0, '', ''} end
local flag = string.sub(v, 1, 1)
local body = string.sub(v, 2)
if flag == ARGV[1] then
  local used = redis.call('GET', KEYS[2])
  return {2, body, used or ''}
end
local ttl = redis.call('PTTL', KEYS[1])
if ttl and ttl > 0 then
  redis.call('SET', KEYS[1], ARGV[1] .. body, 'PX', ttl)
  redis.call('SET', KEYS[2], ARGV[2], 'PX', ttl)
elseif ttl == 0 then
  redis.call('SET', KEYS[1], ARGV[1] .. body, 'PX', 1)
  redis.call('SET', KEYS[2], ARGV[2], 'PX', 1)
else
  redis.call('SET', KEYS[1], ARGV[1] .. body)
  redis.call('SET', KEYS[2], ARGV[2])
end
return {1, body, ''}
`

// revokeUserScript advances a user's revocation cutoff, never rewinding it.
//
// A read-then-write from Go could interleave with a concurrent call and let
// an older cutoff land last, quietly un-revoking sessions an operator just
// killed. Doing the compare and the write in one script removes the window.
//
// Returns 1 when the cutoff advanced, 0 when an equal or newer one was
// already recorded.
const revokeUserScript = `
local prev = redis.call('GET', KEYS[1])
local cutoff = tonumber(ARGV[1])
if prev then
  local prevCutoff = tonumber(prev)
  if prevCutoff and prevCutoff >= cutoff then return 0 end
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1
`

// Value flags for the refresh record: active (not yet rotated) and used.
const (
	flagActive = "A"
	flagUsed   = "U"
)

// RedisStore is a Redis-backed Store. Unlike MemoryStore it is shared
// across instances, so rotation and revocation hold for the whole
// deployment.
type RedisStore struct {
	client     *redis.Client
	prefix     string
	consume    *redis.Script
	revokeUser *redis.Script
}

// RedisStoreOption configures a RedisStore.
type RedisStoreOption func(*RedisStore)

// WithKeyPrefix overrides the Redis key namespace, which defaults to
// "atlas:auth:".
func WithKeyPrefix(prefix string) RedisStoreOption {
	return func(s *RedisStore) { s.prefix = prefix }
}

// NewRedisStore creates a Store backed by an existing Redis client. The
// client is not closed by the Store — its owner keeps that responsibility,
// which is what lets the cache Pillar's client be reused here.
func NewRedisStore(client *redis.Client, opts ...RedisStoreOption) *RedisStore {
	s := &RedisStore{
		client:     client,
		prefix:     defaultKeyPrefix,
		consume:    redis.NewScript(consumeScript),
		revokeUser: redis.NewScript(revokeUserScript),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var _ Store = (*RedisStore)(nil)

func (s *RedisStore) refreshKey(jti string) string { return s.prefix + "rt:" + jti }
func (s *RedisStore) usedKey(jti string) string    { return s.prefix + "rtu:" + jti }
func (s *RedisStore) familyKey(id string) string   { return s.prefix + "fam:" + id }
func (s *RedisStore) userKey(userID string) string { return s.prefix + "usr:" + userID }

func (s *RedisStore) SaveRefresh(ctx context.Context, rec RefreshRecord) error {
	ttl := time.Until(rec.ExpiresAt)
	if ttl <= 0 {
		return fmt.Errorf("auth: refresh record %q already expired", rec.JTI)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("auth: encode refresh record: %w", err)
	}
	if err := s.client.Set(ctx, s.refreshKey(rec.JTI), flagActive+string(body), ttl).Err(); err != nil {
		return fmt.Errorf("auth: save refresh record: %w", err)
	}
	return nil
}

func (s *RedisStore) ConsumeRefresh(ctx context.Context, jti string) (RefreshRecord, error) {
	res, err := s.consume.Run(ctx, s.client,
		[]string{s.refreshKey(jti), s.usedKey(jti)},
		flagUsed, strconv.FormatInt(time.Now().UnixMilli(), 10)).Result()
	if err != nil {
		return RefreshRecord{}, fmt.Errorf("auth: consume refresh record: %w", err)
	}

	parts, ok := res.([]any)
	if !ok || len(parts) < 2 {
		return RefreshRecord{}, fmt.Errorf("auth: unexpected consume result %T", res)
	}
	status, ok := parts[0].(int64)
	if !ok {
		// Never fall through to a default here: an unreadable status that
		// defaulted to "unknown" would silently skip the family revocation
		// a replay is supposed to trigger.
		return RefreshRecord{}, fmt.Errorf("auth: consume status is %T, want an integer", parts[0])
	}
	if status == 0 {
		return RefreshRecord{}, ErrRefreshUnknown
	}

	body, ok := parts[1].(string)
	if !ok {
		return RefreshRecord{}, fmt.Errorf("auth: consume payload is %T, want a string", parts[1])
	}
	var rec RefreshRecord
	if err := json.Unmarshal([]byte(body), &rec); err != nil {
		return RefreshRecord{}, fmt.Errorf("auth: decode refresh record: %w", err)
	}
	if status == 2 {
		if len(parts) > 2 {
			if raw, _ := parts[2].(string); raw != "" {
				if ms, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
					rec.UsedAt = time.UnixMilli(ms)
				}
			}
		}
		return rec, ErrRefreshReused
	}
	return rec, nil
}

func (s *RedisStore) RevokeFamily(ctx context.Context, familyID string, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("auth: revoke family: ttl must be positive, got %s", ttl)
	}
	if err := s.client.Set(ctx, s.familyKey(familyID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("auth: revoke family: %w", err)
	}
	return nil
}

func (s *RedisStore) FamilyRevoked(ctx context.Context, familyID string) (bool, error) {
	n, err := s.client.Exists(ctx, s.familyKey(familyID)).Result()
	if err != nil {
		return false, fmt.Errorf("auth: check family revocation: %w", err)
	}
	return n > 0, nil
}

func (s *RedisStore) RevokeUserBefore(ctx context.Context, userID string, cutoff time.Time, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("auth: revoke user tokens: ttl must be positive, got %s", ttl)
	}
	err := s.revokeUser.Run(ctx, s.client,
		[]string{s.userKey(userID)},
		strconv.FormatInt(cutoff.UnixMilli(), 10),
		ttlMillis(ttl),
	).Err()
	if err != nil {
		return fmt.Errorf("auth: revoke user tokens: %w", err)
	}
	return nil
}

// ttlMillis converts a positive duration to the whole milliseconds Redis
// PX expects. A sub-millisecond ttl rounds up to 1 rather than down to 0:
// PX 0 is a Redis error, and the caller has already been told a
// non-positive ttl is rejected outright, so silently failing in between
// would be the worst of both.
func ttlMillis(ttl time.Duration) int64 {
	if ms := ttl.Milliseconds(); ms > 0 {
		return ms
	}
	return 1
}

func (s *RedisStore) UserRevokedAt(ctx context.Context, userID string) (time.Time, error) {
	value, err := s.client.Get(ctx, s.userKey(userID)).Result()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("auth: read user revocation: %w", err)
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("auth: malformed user revocation marker: %w", err)
	}
	return time.UnixMilli(ms), nil
}

// Store driver names accepted in configuration.
const (
	// StoreDriverNone runs stateless: tokens are signed and validated, but
	// nothing is recorded, so there is no rotation and no revocation.
	StoreDriverNone = "none"
	// StoreDriverMemory keeps state in this process only.
	StoreDriverMemory = "memory"
	// StoreDriverRedis shares state across every instance.
	StoreDriverRedis = "redis"
)

// StoreConfig describes the Store the auth Pillar should build for itself.
// Point it at the same Redis the cache Pillar uses, or pass an existing
// client with auth.WithRedisClient to share one connection pool.
type StoreConfig struct {
	// Driver is "redis", "memory" or "none" (the default).
	Driver string `mapstructure:"driver"`
	// Addr is the Redis address, e.g. "127.0.0.1:6379".
	Addr string `mapstructure:"addr"`
	// Username is the Redis 6+ ACL username, if any.
	Username string `mapstructure:"username"`
	// Password is the Redis password, if any.
	Password string `mapstructure:"password"`
	// DB is the Redis database index.
	DB int `mapstructure:"db"`
	// TLS enables TLS 1.2+ for managed cloud Redis instances.
	TLS bool `mapstructure:"tls"`
	// KeyPrefix overrides the Redis key namespace.
	KeyPrefix string `mapstructure:"key_prefix"`
}

func buildStoreRedisOptions(cfg StoreConfig) *redis.Options {
	opts := &redis.Options{
		Addr:     cfg.Addr,
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.DB,
	}
	if cfg.TLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return opts
}

// buildStore constructs the configured Store. The returned client is
// non-nil only when this Pillar dialled it and must therefore close it.
func buildStore(cfg StoreConfig) (Store, *redis.Client, error) {
	switch cfg.Driver {
	case "", StoreDriverNone:
		return nil, nil, nil

	case StoreDriverMemory:
		return NewMemoryStore(), nil, nil

	case StoreDriverRedis:
		if cfg.Addr == "" {
			return nil, nil, fmt.Errorf("auth: store.addr is required for the %q driver", StoreDriverRedis)
		}
		client := redis.NewClient(buildStoreRedisOptions(cfg))
		// Fail at startup rather than on the first login, and bound how
		// long a wrong address can stall it.
		ctx, cancel := context.WithTimeout(context.Background(), storePingTimeout)
		defer cancel()
		if err := client.Ping(ctx).Err(); err != nil {
			_ = client.Close()
			return nil, nil, fmt.Errorf("auth: store redis ping: %w", err)
		}
		var opts []RedisStoreOption
		if cfg.KeyPrefix != "" {
			opts = append(opts, WithKeyPrefix(cfg.KeyPrefix))
		}
		return NewRedisStore(client, opts...), client, nil

	default:
		return nil, nil, fmt.Errorf("auth: unknown store driver %q, want %q, %q or %q",
			cfg.Driver, StoreDriverRedis, StoreDriverMemory, StoreDriverNone)
	}
}
