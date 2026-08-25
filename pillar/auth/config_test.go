package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// TestConfigDecodesFromYAML runs a realistic config section through the
// same viper path atlas.Core.Unmarshal uses. The nested store block, the
// audience list, the keys list and the duration strings all have to
// survive that trip, and a mapstructure tag typo would otherwise only
// show up as a silently zero-valued field at runtime.
func TestConfigDecodesFromYAML(t *testing.T) {
	const raw = `
auth:
  secret: "0123456789abcdef0123456789abcdef"
  issuer: "my-service"
  audience: ["my-service", "my-service-admin"]
  valid_issuers: ["my-service", "my-service-legacy"]
  valid_audiences: ["my-service"]
  access_expire: 15m
  refresh_expire: 168h
  refresh_absolute_expire: 720h
  leeway: 45s
  signing_method: "HS256"
  key_id: "v2"
  keys:
    - id: "v1"
      secret: "fedcba9876543210fedcba9876543210"
  clients:
    - id: "my-cli"
      refresh_expire: 2160h
      refresh_absolute_expire: 2160h
  header_name: "X-Authorization-Token"
  disable_revocation_check: true
  revocation_fail_open: true
  store:
    driver: "memory"
    addr: "127.0.0.1:6379"
    password: "s3cret"
    db: 3
    key_prefix: "svc:auth:"
`

	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(raw)); err != nil {
		t.Fatalf("read config: %v", err)
	}
	sub := v.Sub("auth")
	if sub == nil {
		t.Fatal("auth section missing")
	}

	var cfg Config
	if err := sub.Unmarshal(&cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if got, want := cfg.Issuer, "my-service"; got != want {
		t.Errorf("issuer = %q, want %q", got, want)
	}
	if got := cfg.Audience; len(got) != 2 || got[0] != "my-service" || got[1] != "my-service-admin" {
		t.Errorf("audience = %v, want both entries", got)
	}
	// The verifying half decodes separately from the signing half, and
	// deliberately holds different values here: a config that mirrored
	// them would pass even if one key were wired to the other's field.
	if got := cfg.ValidIssuers; len(got) != 2 || got[0] != "my-service" || got[1] != "my-service-legacy" {
		t.Errorf("valid_issuers = %v, want both entries", got)
	}
	if got := cfg.ValidAudiences; len(got) != 1 || got[0] != "my-service" {
		t.Errorf("valid_audiences = %v, want [my-service]", got)
	}
	if got, want := cfg.AccessExpire, 15*time.Minute; got != want {
		t.Errorf("access_expire = %s, want %s", got, want)
	}
	if got, want := cfg.RefreshExpire, 168*time.Hour; got != want {
		t.Errorf("refresh_expire = %s, want %s", got, want)
	}
	if got, want := cfg.RefreshAbsoluteExpire, 720*time.Hour; got != want {
		t.Errorf("refresh_absolute_expire = %s, want %s", got, want)
	}
	if got, want := cfg.Leeway, 45*time.Second; got != want {
		t.Errorf("leeway = %s, want %s", got, want)
	}
	if got, want := cfg.KeyID, "v2"; got != want {
		t.Errorf("key_id = %q, want %q", got, want)
	}
	if len(cfg.Keys) != 1 || cfg.Keys[0].ID != "v1" || cfg.Keys[0].Secret == "" {
		t.Errorf("keys = %+v, want one fully populated entry", cfg.Keys)
	}
	if len(cfg.Clients) != 1 || cfg.Clients[0] != (ClientConfig{
		ID:                    "my-cli",
		RefreshExpire:         2160 * time.Hour,
		RefreshAbsoluteExpire: 2160 * time.Hour,
	}) {
		t.Errorf("clients = %+v, want one fully populated entry", cfg.Clients)
	}
	if got, want := cfg.HeaderName, "X-Authorization-Token"; got != want {
		t.Errorf("header_name = %q, want %q", got, want)
	}
	if !cfg.DisableRevocationCheck || !cfg.RevocationFailOpen {
		t.Errorf("bool flags = %v/%v, want both true", cfg.DisableRevocationCheck, cfg.RevocationFailOpen)
	}
	if cfg.Store != (StoreConfig{
		Driver:    "memory",
		Addr:      "127.0.0.1:6379",
		Password:  "s3cret",
		DB:        3,
		KeyPrefix: "svc:auth:",
	}) {
		t.Errorf("store = %+v, want the configured block", cfg.Store)
	}

	// And the decoded config must actually produce a working instance.
	j, err := newJWT(cfg)
	if err != nil {
		t.Fatalf("newJWT from decoded config: %v", err)
	}
	token, err := j.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, err := j.ParseAccess(token); err != nil {
		t.Fatalf("parse: %v", err)
	}
}

// TestExampleConfigIsValid guards the shipped sample: a config that fails
// newJWT would send every reader straight into a startup error.
func TestExampleConfigIsValid(t *testing.T) {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath("../../example")
	if err := v.ReadInConfig(); err != nil {
		t.Skipf("example config not readable: %v", err)
	}
	sub := v.Sub("auth")
	if sub == nil {
		t.Fatal("example config has no auth section")
	}

	var cfg Config
	if err := sub.Unmarshal(&cfg); err != nil {
		t.Fatalf("unmarshal example config: %v", err)
	}
	if _, err := newJWT(cfg); err != nil {
		t.Fatalf("example config is not loadable: %v", err)
	}
	store, owned, err := buildStore(cfg.Store)
	if err != nil {
		t.Fatalf("example store config is not loadable: %v", err)
	}
	if owned != nil {
		_ = owned.Close()
	}
	if store == nil {
		t.Fatal("example config leaves the store disabled; the /refresh route would not work")
	}
}
