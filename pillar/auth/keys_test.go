package auth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func ecKeyPEM(t *testing.T) (private, public string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal ec key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal ec public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
}

func rsaKeyPEM(t *testing.T) (private, public string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal rsa public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
}

// asymKeyPEM generates a key pair valid for the named algorithm.
func asymKeyPEM(t *testing.T, method string) (private, public string) {
	t.Helper()
	var curve elliptic.Curve
	switch method {
	case "ES256":
		curve = elliptic.P256()
	case "ES384":
		curve = elliptic.P384()
	case "ES512":
		curve = elliptic.P521()
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		return rsaKeyPEM(t)
	case "EdDSA":
		pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate ed25519 key: %v", err)
		}
		return pemBlock(t, "PRIVATE KEY", pkcs8(t, privKey)), pemBlock(t, "PUBLIC KEY", pkix(t, pubKey))
	default:
		t.Fatalf("no key generator for %s", method)
	}

	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}
	return pemBlock(t, "PRIVATE KEY", pkcs8(t, key)), pemBlock(t, "PUBLIC KEY", pkix(t, &key.PublicKey))
}

func pkcs8(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return der
}

func pkix(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return der
}

func pemBlock(t *testing.T, typ string, der []byte) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

// TestKeyRotation_OldKeyStillVerifies is the point of the whole keyring:
// installing a new signing key must not invalidate the tokens signed with
// the previous one, or every rotation logs the entire user base out.
func TestKeyRotation_OldKeyStillVerifies(t *testing.T) {
	old := newTestJWT(t, func(c *Config) {
		c.Secret = testSecret
		c.KeyID = "v1"
	})
	oldToken, err := old.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	rotated := newTestJWT(t, func(c *Config) {
		c.Secret = otherSecret
		c.KeyID = "v2"
		c.Keys = []KeyConfig{{ID: "v1", Secret: testSecret}}
	})

	claims, err := rotated.ParseAccess(oldToken)
	if err != nil {
		t.Fatalf("token signed with the retired key was rejected: %v", err)
	}
	if claims.UserID != "u1" {
		t.Fatalf("uid = %q, want u1", claims.UserID)
	}

	// New tokens are stamped with the new kid, so the old key can be
	// dropped once the last token signed with it has expired.
	newToken, err := rotated.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	parsed, _, err := jwt.NewParser().ParseUnverified(newToken, &Claims{})
	if err != nil {
		t.Fatalf("parse unverified: %v", err)
	}
	if kid, _ := parsed.Header["kid"].(string); kid != "v2" {
		t.Fatalf("kid header = %q, want v2", kid)
	}

	// And a key that was never configured is not trusted.
	stranger := newTestJWT(t, func(c *Config) {
		c.Secret = otherSecret
		c.KeyID = "v2"
	})
	if _, err := stranger.ParseAccess(oldToken); err == nil {
		t.Fatal("token signed with an unconfigured key was accepted")
	}
}

// TestKeyring_ConfigErrors covers key configurations that must be caught
// at startup.
func TestKeyring_ConfigErrors(t *testing.T) {
	priv, _ := ecKeyPEM(t)

	cases := []struct {
		name string
		cfg  Config
		// contains, when set, pins the reason. Without it a case can pass
		// for the wrong reason — "some error was returned" is not the same
		// assertion as "this mistake was diagnosed".
		contains string
	}{
		{
			// A P-256 key under ES512 starts cleanly today and then fails
			// every single signing attempt with a bare "key is invalid".
			name:     "ecdsa curve does not match the algorithm",
			cfg:      Config{SigningMethod: "ES512", PrivateKey: priv},
			contains: "requires a P-521 key",
		},
		{
			name:     "rsa key below the RFC 7518 floor",
			cfg:      Config{SigningMethod: "RS256", PrivateKey: weakRSAKeyPEM(t)},
			contains: "at least 2048 bits",
		},
		{
			name:     "negative access_expire",
			cfg:      Config{Secret: testSecret, AccessExpire: -time.Minute},
			contains: "access_expire must be positive",
		},
		{
			name:     "negative refresh_expire",
			cfg:      Config{Secret: testSecret, RefreshExpire: -time.Hour},
			contains: "refresh_expire must be positive",
		},
		{
			name:     "negative leeway",
			cfg:      Config{Secret: testSecret, Leeway: -time.Second},
			contains: "leeway must not be negative",
		},
		{
			// Additional keys are only reachable by kid, so the active key
			// must have one too or its own tokens become unverifiable
			// after the next rotation.
			name: "additional keys without an active key id",
			cfg: Config{
				Secret: testSecret,
				Keys:   []KeyConfig{{ID: "v1", Secret: otherSecret}},
			},
		},
		{
			name: "additional key without an id",
			cfg: Config{
				Secret: testSecret,
				KeyID:  "v2",
				Keys:   []KeyConfig{{Secret: otherSecret}},
			},
		},
		{
			name: "duplicate key id",
			cfg: Config{
				Secret: testSecret,
				KeyID:  "v1",
				Keys:   []KeyConfig{{ID: "v1", Secret: otherSecret}},
			},
		},
		{
			name: "short secret on an additional key",
			cfg: Config{
				Secret: testSecret,
				KeyID:  "v2",
				Keys:   []KeyConfig{{ID: "v1", Secret: "short"}},
			},
		},
		{
			name: "hmac method given a key pair",
			cfg:  Config{SigningMethod: "HS256", PrivateKey: priv},
		},
		{
			name: "asymmetric method given a shared secret",
			cfg:  Config{SigningMethod: "ES256", Secret: testSecret},
		},
		{
			name: "key type does not match the algorithm",
			cfg:  Config{SigningMethod: "RS256", PrivateKey: priv},
		},
		{
			name: "asymmetric method with no key material",
			cfg:  Config{SigningMethod: "ES256"},
		},
		{
			name: "malformed pem",
			cfg:  Config{SigningMethod: "ES256", PrivateKey: "-----BEGIN EC PRIVATE KEY-----\nnope\n-----END EC PRIVATE KEY-----"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newJWT(tc.cfg)
			if err == nil {
				t.Fatal("expected a configuration error, got nil")
			}
			if tc.contains != "" && !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.contains)
			}
		})
	}
}

// weakRSAKeyPEM builds a key that signs perfectly well and is far too
// short to be trusted — the case golang-jwt accepts without comment.
func weakRSAKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate weak rsa key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

// TestAsymmetric_SignerAndVerifier models the reason to use RS/ES at all:
// the verifying service holds only the public key, so a compromised
// downstream cannot mint tokens of its own.
//
// Every algorithm the README advertises is exercised, because the curve
// and key-type checks branch per family: an ES384 or EdDSA deployment
// that only ever got tested through ES256 would find out at the first
// login.
func TestAsymmetric_SignerAndVerifier(t *testing.T) {
	for _, method := range []string{"ES256", "ES384", "ES512", "RS256", "PS256", "EdDSA"} {
		t.Run(method, func(t *testing.T) {
			priv, pub := asymKeyPEM(t, method)

			signer := newTestJWT(t, func(c *Config) {
				c.Secret = ""
				c.SigningMethod = method
				c.PrivateKey = priv
			})
			verifier := newTestJWT(t, func(c *Config) {
				c.Secret = ""
				c.SigningMethod = method
				c.PublicKey = pub
			})

			token, err := signer.GenerateAccess("u1", nil)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			claims, err := verifier.ParseAccess(token)
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if claims.UserID != "u1" {
				t.Fatalf("uid = %q, want u1", claims.UserID)
			}
			if _, err := verifier.GenerateAccess("u1", nil); err == nil {
				t.Fatal("a public-key-only service was able to mint a token")
			}
		})
	}
}

// TestAlgConfusion_RejectsHMACOnAsymmetricConfig is the classic JWT
// attack: the public key is not secret, so an attacker re-signs the token
// with HS256 keyed by the public key bytes and hopes the verifier picks
// the algorithm from the token header. WithValidMethods pins it instead.
func TestAlgConfusion_RejectsHMACOnAsymmetricConfig(t *testing.T) {
	priv, pub := ecKeyPEM(t)
	verifier := newTestJWT(t, func(c *Config) {
		c.Secret = ""
		c.SigningMethod = "ES256"
		c.PrivateKey = priv
	})

	forged := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		UserID:    "attacker",
		TokenType: TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	signed, err := forged.SignedString([]byte(pub))
	if err != nil {
		t.Fatalf("sign forged token: %v", err)
	}
	if _, err := verifier.ParseAccess(signed); err == nil {
		t.Fatal("alg-confusion token was accepted")
	}
}

// TestKeyFromFile checks the deployment shape where keys are mounted as
// files rather than inlined in config.
func TestKeyFromFile(t *testing.T) {
	priv, _ := ecKeyPEM(t)
	path := filepath.Join(t.TempDir(), "jwt-key.pem")
	if err := os.WriteFile(path, []byte(priv), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	j := newTestJWT(t, func(c *Config) {
		c.Secret = ""
		c.SigningMethod = "ES256"
		c.PrivateKey = path
	})
	token, err := j.GenerateAccess("u1", nil)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := j.ParseAccess(token); err != nil {
		t.Fatalf("verify: %v", err)
	}

	if _, err := newJWT(Config{SigningMethod: "ES256", PrivateKey: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
		t.Fatal("a missing key file was accepted")
	}
}

// TestKeyPairMustMatch covers a half-finished key rollout: the private key
// was replaced but the deployment still mounts the previous public key.
// Both parse and both are the right type, so nothing but an explicit pair
// check catches it — and without one the service starts cleanly and then
// rejects every token it just signed.
func TestKeyPairMustMatch(t *testing.T) {
	priv, pub := ecKeyPEM(t)
	_, stalePub := ecKeyPEM(t)

	if _, err := newJWT(Config{SigningMethod: "ES256", PrivateKey: priv, PublicKey: stalePub}); err == nil {
		t.Fatal("a mismatched private/public pair was accepted")
	}
	if _, err := newJWT(Config{SigningMethod: "ES256", PrivateKey: priv, PublicKey: pub}); err != nil {
		t.Fatalf("a matching pair was rejected: %v", err)
	}
}

// TestDocumentedRotationConfigs keeps the README's rotation recipes
// loadable. Both are copied from the docs; an operator following them on a
// restart finds out immediately whether they work.
func TestDocumentedRotationConfigs(t *testing.T) {
	privV2, _ := ecKeyPEM(t)
	_, pubV1 := ecKeyPEM(t)

	t.Run("asymmetric to asymmetric", func(t *testing.T) {
		j, err := newJWT(Config{
			SigningMethod: "ES256",
			PrivateKey:    privV2,
			KeyID:         "v2",
			Keys:          []KeyConfig{{ID: "v1", PublicKey: pubV1}},
		})
		if err != nil {
			t.Fatalf("documented config failed to load: %v", err)
		}
		token, err := j.GenerateAccess("u1", nil)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		if _, err := j.ParseAccess(token); err != nil {
			t.Fatalf("verify: %v", err)
		}
	})

	t.Run("shared secret to asymmetric", func(t *testing.T) {
		// An entry in keys inherits signing_method unless it names one, so
		// a legacy HMAC key has to say so explicitly.
		legacy := newTestJWT(t, func(c *Config) {
			c.Secret = testSecret
			c.KeyID = "v1"
		})
		legacyToken, err := legacy.GenerateAccess("u1", nil)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}

		migrated, err := newJWT(Config{
			Issuer:        "test",
			ValidIssuers:  []string{"test"},
			SigningMethod: "ES256",
			PrivateKey:    privV2,
			KeyID:         "v2",
			Keys:          []KeyConfig{{ID: "v1", Method: "HS256", Secret: testSecret}},
		})
		if err != nil {
			t.Fatalf("documented config failed to load: %v", err)
		}
		if _, err := migrated.ParseAccess(legacyToken); err != nil {
			t.Fatalf("token signed with the legacy secret was rejected: %v", err)
		}

		// Omitting method is the mistake the docs warn about.
		if _, err := newJWT(Config{
			SigningMethod: "ES256",
			PrivateKey:    privV2,
			KeyID:         "v2",
			Keys:          []KeyConfig{{ID: "v1", Secret: testSecret}},
		}); err == nil {
			t.Fatal("a secret entry inheriting ES256 was accepted")
		}
	})
}
