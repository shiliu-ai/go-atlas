package auth

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// minHMACSecretLen is the shortest HMAC secret accepted. RFC 7518 §3.2
// requires a key at least as long as the hash output — 32 bytes for
// HS256. Shorter secrets are brute-forceable offline from a single
// captured token, so they are rejected at Init rather than warned about.
const minHMACSecretLen = 32

// minRSAKeyBits is the shortest RSA modulus accepted. RFC 7518 §3.3 makes
// 2048 bits a MUST for the RS* and PS* algorithms; golang-jwt happily
// signs with a weaker key, so the floor is enforced here.
const minRSAKeyBits = 2048

// KeyConfig describes one signing or verification key. The auth Pillar
// signs with the key declared directly on Config and additionally accepts
// tokens signed by any key listed in Config.Keys, which is what makes
// zero-downtime secret rotation possible: publish the new key as the
// active one, keep the previous key in Keys until every token signed with
// it has expired, then drop it.
//
// Exactly one of Secret (HMAC) or PrivateKey/PublicKey (asymmetric) is
// used, selected by Method. Verification-only entries may omit the
// private half.
type KeyConfig struct {
	// ID is the "kid" JOSE header stamped on tokens signed with this key
	// and used to look the key up during verification. Required once more
	// than one key is configured.
	ID string `mapstructure:"id"`
	// Method is the JWA algorithm: HS256/384/512, RS256/384/512,
	// PS256/384/512, ES256/384/512 or EdDSA.
	Method string `mapstructure:"method"`
	// Secret is the shared secret for the HS* methods.
	Secret string `mapstructure:"secret"`
	// PrivateKey is a PEM-encoded private key for the asymmetric methods,
	// given inline or as a path to a PEM file.
	PrivateKey string `mapstructure:"private_key"`
	// PublicKey is a PEM-encoded public key or certificate. Optional when
	// PrivateKey is set — the public half is derived from it.
	PublicKey string `mapstructure:"public_key"`
}

// keyEntry is one resolved key: the material to sign with (nil for
// verification-only keys) and the material to verify with.
type keyEntry struct {
	kid    string
	method jwt.SigningMethod
	sign   any
	verify any
}

// keyring holds the active signing key plus every key tokens may be
// verified against.
type keyring struct {
	active *keyEntry
	all    []*keyEntry
	byKID  map[string]*keyEntry
	algs   []string
}

// buildKeyring resolves Config into a keyring, validating key material up
// front so a misconfigured service fails at startup instead of at the
// first request.
func buildKeyring(cfg Config) (*keyring, error) {
	active, err := loadKey(KeyConfig{
		ID:         cfg.KeyID,
		Method:     cfg.SigningMethod,
		Secret:     cfg.Secret,
		PrivateKey: cfg.PrivateKey,
		PublicKey:  cfg.PublicKey,
	})
	if err != nil {
		return nil, err
	}

	kr := &keyring{
		active: active,
		all:    []*keyEntry{active},
		byKID:  make(map[string]*keyEntry, 1+len(cfg.Keys)),
	}
	if active.kid != "" {
		kr.byKID[active.kid] = active
	}

	for i, kc := range cfg.Keys {
		// Additional keys inherit the active method when they do not name
		// one, which is the common case for a plain secret rotation.
		if kc.Method == "" {
			kc.Method = active.method.Alg()
		}
		entry, err := loadKey(kc)
		if err != nil {
			return nil, fmt.Errorf("auth: keys[%d]: %w", i, err)
		}
		if entry.kid == "" {
			return nil, fmt.Errorf("auth: keys[%d]: id is required for additional keys", i)
		}
		if _, dup := kr.byKID[entry.kid]; dup {
			return nil, fmt.Errorf("auth: duplicate key id %q", entry.kid)
		}
		kr.byKID[entry.kid] = entry
		kr.all = append(kr.all, entry)
	}

	// Additional keys are only reachable by kid, so an unnamed active key
	// would make every rotated-out token unverifiable.
	if len(cfg.Keys) > 0 && active.kid == "" {
		return nil, fmt.Errorf("auth: key_id is required when additional keys are configured")
	}

	seen := make(map[string]bool, len(kr.all))
	for _, e := range kr.all {
		if alg := e.method.Alg(); !seen[alg] {
			seen[alg] = true
			kr.algs = append(kr.algs, alg)
		}
	}
	return kr, nil
}

// keyfunc is the jwt.Keyfunc used for verification. A token carrying a
// "kid" is verified against exactly that key; a token without one is
// offered every key whose algorithm matches the token header, which keeps
// tokens issued before a kid was configured verifiable across a rotation.
//
// The algorithm is pinned to the configured set by WithValidMethods before
// this is reached, so an attacker cannot swap a token to "none" or
// downgrade an RS256 deployment to HS256 with the public key as the HMAC
// secret. The per-key check below additionally prevents cross-key
// algorithm confusion within the configured set.
func (k *keyring) keyfunc(t *jwt.Token) (any, error) {
	alg := t.Method.Alg()

	if kid, ok := t.Header["kid"].(string); ok && kid != "" {
		entry, found := k.byKID[kid]
		if !found {
			return nil, fmt.Errorf("auth: unknown key id %q", kid)
		}
		if entry.method.Alg() != alg {
			return nil, jwt.ErrTokenSignatureInvalid
		}
		return entry.verify, nil
	}

	set := jwt.VerificationKeySet{}
	for _, entry := range k.all {
		if entry.method.Alg() == alg {
			set.Keys = append(set.Keys, entry.verify)
		}
	}
	if len(set.Keys) == 0 {
		return nil, jwt.ErrTokenSignatureInvalid
	}
	return set, nil
}

// loadKey resolves one KeyConfig into a keyEntry.
//
// Private material is optional: a service that only validates tokens
// minted elsewhere configures nothing but a public key, and must not be
// able to sign. That is enforced where it matters, at signing time.
func loadKey(kc KeyConfig) (*keyEntry, error) {
	if kc.Method == "" {
		kc.Method = jwt.SigningMethodHS256.Alg()
	}
	method := jwt.GetSigningMethod(kc.Method)
	if method == nil {
		return nil, fmt.Errorf("auth: unknown signing method %q", kc.Method)
	}
	// "none" is a valid JWA name and a total bypass of signature checks.
	if strings.EqualFold(kc.Method, "none") {
		return nil, fmt.Errorf("auth: signing method %q is not allowed", kc.Method)
	}

	entry := &keyEntry{kid: kc.ID, method: method}

	switch method.(type) {
	case *jwt.SigningMethodHMAC:
		if kc.PrivateKey != "" || kc.PublicKey != "" {
			return nil, fmt.Errorf("auth: %s uses a shared secret, not a key pair", kc.Method)
		}
		if len(kc.Secret) < minHMACSecretLen {
			return nil, fmt.Errorf(
				"auth: %s secret must be at least %d bytes, got %d — generate one with `openssl rand -base64 48`",
				kc.Method, minHMACSecretLen, len(kc.Secret))
		}
		secret := []byte(kc.Secret)
		entry.sign, entry.verify = secret, secret
		return entry, nil
	}

	if kc.Secret != "" {
		return nil, fmt.Errorf("auth: %s uses a key pair, not a shared secret", kc.Method)
	}

	if kc.PrivateKey != "" {
		priv, err := parsePrivateKey(kc.PrivateKey, method)
		if err != nil {
			return nil, err
		}
		entry.sign = priv
		entry.verify = publicPart(priv)
	}
	if kc.PublicKey != "" {
		pub, err := parsePublicKey(kc.PublicKey, method)
		if err != nil {
			return nil, err
		}
		// Both halves configured: they must actually be a pair. A stale
		// public_key left behind by a half-finished key rollout would
		// otherwise start cleanly and then reject every token this very
		// service just signed.
		if entry.sign != nil && !samePublicKey(publicPart(entry.sign), pub) {
			return nil, fmt.Errorf("auth: private_key and public_key are not a pair")
		}
		entry.verify = pub
	}

	if entry.verify == nil {
		return nil, fmt.Errorf("auth: %s requires private_key or public_key", kc.Method)
	}
	return entry, nil
}

// readPEM accepts either inline PEM or a path to a PEM file, so keys can
// be mounted as files in production and inlined in tests.
func readPEM(v string) ([]byte, error) {
	if strings.Contains(v, "-----BEGIN") {
		return []byte(v), nil
	}
	data, err := os.ReadFile(v)
	if err != nil {
		return nil, fmt.Errorf("auth: read key file: %w", err)
	}
	return data, nil
}

func parsePrivateKey(v string, method jwt.SigningMethod) (any, error) {
	data, err := readPEM(v)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("auth: private_key is not valid PEM")
	}

	var key any
	if key, err = x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			if key, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
				return nil, fmt.Errorf("auth: parse private_key: unsupported or malformed key")
			}
		}
	}
	if err := checkKeyType(key, method); err != nil {
		return nil, err
	}
	return key, nil
}

func parsePublicKey(v string, method jwt.SigningMethod) (any, error) {
	data, err := readPEM(v)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("auth: public_key is not valid PEM")
	}

	var key any
	if key, err = x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		if cert, cerr := x509.ParseCertificate(block.Bytes); cerr == nil {
			key = cert.PublicKey
		} else if rsaKey, rerr := x509.ParsePKCS1PublicKey(block.Bytes); rerr == nil {
			key = rsaKey
		} else {
			return nil, fmt.Errorf("auth: parse public_key: unsupported or malformed key")
		}
	}
	if err := checkKeyType(key, method); err != nil {
		return nil, err
	}
	return key, nil
}

// publicPart derives the verification key from a private key so callers
// only have to configure one of the two.
func publicPart(priv any) any {
	switch k := priv.(type) {
	case *rsa.PrivateKey:
		return &k.PublicKey
	case *ecdsa.PrivateKey:
		return &k.PublicKey
	case ed25519.PrivateKey:
		return k.Public()
	}
	return nil
}

// samePublicKey reports whether two public keys are the same. Every key
// type this package accepts implements Equal; a type that somehow does not
// is left uncompared rather than rejected.
func samePublicKey(a, b any) bool {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	e, ok := a.(equaler)
	if !ok {
		return true
	}
	return e.Equal(b)
}

// checkKeyType rejects a key that cannot be used with the declared
// algorithm. Three things go wrong here and all of them must go wrong at
// startup rather than at the first request:
//
//   - the wrong key type — an ECDSA key configured for RS256;
//   - the wrong ECDSA curve — a P-256 key configured for ES512, which
//     signs nothing and reports only "key is invalid";
//   - an RSA modulus below the RFC 7518 §3.3 floor, which is the same
//     class of mistake as a short HMAC secret and is rejected the same way.
func checkKeyType(key any, method jwt.SigningMethod) error {
	switch m := method.(type) {
	case *jwt.SigningMethodRSA:
		return checkRSAKey(key, m.Alg())
	case *jwt.SigningMethodRSAPSS:
		return checkRSAKey(key, m.Alg())
	case *jwt.SigningMethodECDSA:
		return checkECDSAKey(key, m)
	case *jwt.SigningMethodEd25519:
		switch key.(type) {
		case ed25519.PrivateKey, ed25519.PublicKey:
			return nil
		}
	}
	return fmt.Errorf("auth: key of type %T cannot be used with %s", key, method.Alg())
}

func checkRSAKey(key any, alg string) error {
	var bits int
	switch k := key.(type) {
	case *rsa.PrivateKey:
		bits = k.N.BitLen()
	case *rsa.PublicKey:
		bits = k.N.BitLen()
	default:
		return fmt.Errorf("auth: key of type %T cannot be used with %s", key, alg)
	}
	if bits < minRSAKeyBits {
		return fmt.Errorf(
			"auth: %s requires an RSA key of at least %d bits, got %d — generate one with `openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:%d`",
			alg, minRSAKeyBits, bits, minRSAKeyBits)
	}
	return nil
}

// checkECDSAKey pins the curve to the one the algorithm names. golang-jwt
// compares the two at signing time and returns a bare "key is invalid",
// so a mismatch that starts cleanly would take every token issue down
// with no indication of why.
func checkECDSAKey(key any, method *jwt.SigningMethodECDSA) error {
	var bits int
	switch k := key.(type) {
	case *ecdsa.PrivateKey:
		bits = k.Curve.Params().BitSize
	case *ecdsa.PublicKey:
		bits = k.Curve.Params().BitSize
	default:
		return fmt.Errorf("auth: key of type %T cannot be used with %s", key, method.Alg())
	}
	if bits != method.CurveBits {
		return fmt.Errorf("auth: %s requires a P-%d key, got P-%d",
			method.Alg(), method.CurveBits, bits)
	}
	return nil
}
