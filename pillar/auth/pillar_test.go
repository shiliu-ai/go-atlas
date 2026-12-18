package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/shiliu-ai/go-atlas/atlas"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// bootAuth brings the Pillar up through the real atlas lifecycle. The
// wiring in Init is the one place a mistake is invisible: a Store that
// silently fails to attach leaves the service issuing tokens it can never
// revoke, and every unit test that constructs a JWT directly would still
// pass.
func bootAuth(t *testing.T, authSection string, opts ...Option) *JWT {
	t.Helper()
	dir := t.TempDir()
	content := "server:\n  port: 0\nlog:\n  level: error\n" + authSection
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	a := atlas.New("authtest", atlas.WithConfigPaths(dir), Pillar(opts...))
	j := Of(a)
	t.Cleanup(func() { _ = j.Stop(context.Background()) })
	return j
}

const memoryStoreSection = `auth:
  secret: "0123456789abcdef0123456789abcdef"
  issuer: "authtest"
  valid_issuers: ["authtest"]
  store:
    driver: "memory"
`

func TestPillar_StoreFromConfig(t *testing.T) {
	j := bootAuth(t, memoryStoreSection)

	if _, ok := j.store.(*MemoryStore); !ok {
		t.Fatalf("store = %T, want *MemoryStore", j.store)
	}
	if j.ownedClient != nil {
		t.Fatal("memory driver reported an owned client; Stop would close something it never dialled")
	}
	if j.logger == nil {
		t.Fatal("logger was not wired; the reuse-detection warnings would go nowhere")
	}

	// The wiring has to actually work end to end, not merely be non-nil.
	ctx := context.Background()
	pair, err := j.GeneratePair(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	if _, err := j.Refresh(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("refresh through the booted pillar: %v", err)
	}
}

// TestPillar_NoStoreIsStateless pins the documented default: without a
// store the Pillar still signs and validates, and the operations that
// need server-side state say so plainly instead of pretending to work.
func TestPillar_NoStoreIsStateless(t *testing.T) {
	j := bootAuth(t, "auth:\n  secret: \"0123456789abcdef0123456789abcdef\"\n")

	if j.store != nil {
		t.Fatalf("store = %T, want nil with no driver configured", j.store)
	}
	ctx := context.Background()
	if _, err := j.Refresh(ctx, "irrelevant"); !errors.Is(err, ErrNoStore) {
		t.Fatalf("Refresh without a store = %v, want ErrNoStore", err)
	}
	if err := j.RevokeAll(ctx, "u1"); !errors.Is(err, ErrNoStore) {
		t.Fatalf("RevokeAll without a store = %v, want ErrNoStore", err)
	}
	// Tokens still work; only the stateful half is off.
	if _, err := j.GeneratePair(ctx, "u1", nil); err != nil {
		t.Fatalf("generate pair: %v", err)
	}
}

// TestPillar_InjectedStoreWins covers the precedence rule. Getting it
// backwards would hand the service a store the operator did not choose.
func TestPillar_InjectedStoreWins(t *testing.T) {
	injected := NewMemoryStore()
	j := bootAuth(t, `auth:
  secret: "0123456789abcdef0123456789abcdef"
  store:
    driver: "redis"
    addr: "127.0.0.1:1"
`, WithStore(injected))

	// Note what this also proves: the redis block was never dialled. Port 1
	// is not listening, so a config that took precedence would have failed
	// the startup ping and panicked before returning.
	if j.store != Store(injected) {
		t.Fatalf("store = %#v, want the injected one", j.store)
	}
	if j.ownedClient != nil {
		t.Fatal("an injected store must not leave an owned client behind")
	}
}

func TestPillar_InjectedRedisClientIsBorrowed(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr(), MaxRetries: -1})
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		t.Skipf("redis not reachable at %s: %v", testRedisAddr(), err)
	}
	defer func() { _ = client.Close() }()

	j := bootAuth(t, `auth:
  secret: "0123456789abcdef0123456789abcdef"
  store:
    key_prefix: "atlas:authtest:injected:"
`, WithRedisClient(client))

	rs, ok := j.store.(*RedisStore)
	if !ok {
		t.Fatalf("store = %T, want *RedisStore", j.store)
	}
	if rs.prefix != "atlas:authtest:injected:" {
		t.Fatalf("key prefix = %q, want the configured one", rs.prefix)
	}
	if j.ownedClient != nil {
		t.Fatal("a borrowed client was recorded as owned; Stop would close the caller's pool")
	}

	// Stop must leave a borrowed client usable — closing someone else's
	// connection pool takes down whatever else is sharing it.
	if err := j.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("Stop closed a client it does not own: %v", err)
	}
}

// TestPillar_StopClosesOwnedClientOnce covers both halves of Stop: it does
// close what it dialled, and calling it twice is not an error.
func TestPillar_StopClosesOwnedClientOnce(t *testing.T) {
	addr := testRedisAddr()
	probe := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	err := probe.Ping(context.Background()).Err()
	_ = probe.Close()
	if err != nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}

	j := bootAuth(t, "auth:\n  secret: \"0123456789abcdef0123456789abcdef\"\n"+
		"  store:\n    driver: \"redis\"\n    addr: \""+addr+"\"\n"+
		"    key_prefix: \"atlas:authtest:owned:\"\n")

	owned := j.ownedClient
	if owned == nil {
		t.Fatal("redis driver did not record the client it dialled; it would leak on Stop")
	}

	ctx := context.Background()
	if err := j.Stop(ctx); err != nil {
		t.Fatalf("first stop: %v", err)
	}
	if err := owned.Ping(ctx).Err(); err == nil {
		t.Fatal("Stop left the client it dialled open")
	}
	if err := j.Stop(ctx); err != nil {
		t.Fatalf("second stop: %v, want nil — shutdown paths get retried", err)
	}
}

// TestPillar_BadConfigFailsStartup: a service that cannot build its auth
// keys must not come up serving requests without them.
func TestPillar_BadConfigFailsStartup(t *testing.T) {
	dir := t.TempDir()
	content := "server:\n  port: 0\nlog:\n  level: error\nauth:\n  secret: \"too-short\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("a service with an unusable auth secret started anyway")
		}
	}()
	atlas.New("authtest", atlas.WithConfigPaths(dir), Pillar())
}

// TestPillar_AllOptionsSurviveInit guards the wholesale copy in Init.
//
// Init takes everything newJWT derived from config with `*j = *initialized`
// and then puts the Option-set fields back by hand. That direction is the
// safe one — a newly added config field can never be forgotten — but it
// moves the risk onto the put-back list: an Option whose field is missing
// there is silently erased, and the feature it configures simply stops
// happening. WithClaimsLoader in particular had no coverage through this
// path at all, so dropping it would have gone unnoticed.
func TestPillar_AllOptionsSurviveInit(t *testing.T) {
	injected := NewMemoryStore()
	loaded := make(chan string, 1)

	j := bootAuth(t, memoryStoreSection,
		WithStore(injected),
		WithClaimsLoader(func(_ context.Context, userID string) (map[string]any, error) {
			loaded <- userID
			return map[string]any{"role": "reloaded"}, nil
		}),
	)

	if j.store != Store(injected) {
		t.Errorf("WithStore did not survive Init: store = %#v", j.store)
	}
	if j.loader == nil {
		t.Fatal("WithClaimsLoader did not survive Init")
	}
	if j.policies == nil || j.keys == nil {
		t.Fatal("config-derived fields were not copied")
	}

	// Non-nil is not the same as wired: run a refresh and check the loader
	// actually ran and its result reached the new token.
	ctx := context.Background()
	pair, err := j.GeneratePair(ctx, "u1", map[string]any{"role": "stale"})
	if err != nil {
		t.Fatalf("generate pair: %v", err)
	}
	rotated, err := j.Refresh(ctx, pair.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	select {
	case userID := <-loaded:
		if userID != "u1" {
			t.Errorf("loader called with %q, want u1", userID)
		}
	default:
		t.Fatal("the loader was never called")
	}
	claims, err := j.ParseAccess(rotated.AccessToken)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if claims.Metadata["role"] != "reloaded" {
		t.Errorf("role = %v, want the reloaded value", claims.Metadata["role"])
	}
}

// TestPillar_BorrowedRedisClientSurvivesInit is the same guard for the
// third Option, which Init reads after the copy rather than before.
func TestPillar_BorrowedRedisClientSurvivesInit(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr(), MaxRetries: -1})
	if err := client.Ping(context.Background()).Err(); err != nil {
		_ = client.Close()
		t.Skipf("redis not reachable at %s: %v", testRedisAddr(), err)
	}
	defer func() { _ = client.Close() }()

	j := bootAuth(t, "auth:\n  secret: \"0123456789abcdef0123456789abcdef\"\n"+
		"  store:\n    key_prefix: \"atlas:authtest:optsurvive:\"\n", WithRedisClient(client))

	rs, ok := j.store.(*RedisStore)
	if !ok {
		t.Fatalf("WithRedisClient did not survive Init: store = %T", j.store)
	}
	if rs.client != client {
		t.Error("the Store was built on a different client than the one injected")
	}
}

// fakeRedisPillar mimics cache.Pillar() by implementing atlas.Pillar and Client().
type fakeRedisPillar struct {
	client *redis.Client
}

func (f *fakeRedisPillar) Name() string                 { return "redis" }
func (f *fakeRedisPillar) Init(_ *atlas.Core) error     { return nil }
func (f *fakeRedisPillar) Stop(_ context.Context) error { return nil }
func (f *fakeRedisPillar) Client() *redis.Client        { return f.client }

func TestPillar_WithSharedRedisResolvesEarlierPillar(t *testing.T) {
	// Client does not need a live server for construction; we only verify wiring
	// and ownership semantics.
	shared := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = shared.Close() }()

	dir := t.TempDir()
	content := "server:\n  port: 0\nlog:\n  level: error\nauth:\n  secret: \"0123456789abcdef0123456789abcdef\"\n  store:\n    key_prefix: \"atlas:shared:\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	a := atlas.New("shared-redis-test",
		atlas.WithConfigPaths(dir),
		func(a *atlas.Atlas) { a.Register(&fakeRedisPillar{client: shared}) },
		Pillar(WithSharedRedis()),
	)
	j := Of(a)

	rs, ok := j.store.(*RedisStore)
	if !ok {
		t.Fatalf("store = %T, want *RedisStore", j.store)
	}
	if rs.client != shared {
		t.Fatal("WithSharedRedis did not bind the earlier Redis pillar's client")
	}
	if rs.prefix != "atlas:shared:" {
		t.Fatalf("key prefix = %q, want atlas:shared:", rs.prefix)
	}
	if j.ownedClient != nil {
		t.Fatal("shared client must not be owned by auth pillar")
	}
}

func TestPillar_WithSharedRedisFailsWithoutPriorRedisPillar(t *testing.T) {
	dir := t.TempDir()
	content := "server:\n  port: 0\nlog:\n  level: error\nauth:\n  secret: \"0123456789abcdef0123456789abcdef\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic when WithSharedRedis is used without a prior Redis pillar")
		}
	}()
	_ = atlas.New("missing-shared-redis", atlas.WithConfigPaths(dir), Pillar(WithSharedRedis()))
}
