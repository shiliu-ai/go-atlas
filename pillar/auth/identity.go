package auth

import (
	"fmt"
	"slices"

	"github.com/golang-jwt/jwt/v5"
)

// Two claims say who a token belongs to: "iss" names who signed it and
// "aud" names who may accept it. Each is meaningful in two opposite
// directions — what this service stamps on the tokens it signs, and what
// it demands of the tokens it verifies — and a service that only verifies
// another service's tokens has different answers for the two.
//
// Config keeps them apart: Issuer and Audience are stamped when signing,
// ValidIssuers and ValidAudiences are required when verifying, and
// neither falls back to the other.
//
// One field per claim, doing both jobs, is a trap. It reads fine on a
// service that signs and verifies its own tokens, where both answers are
// the same word. On a service that only verifies, the obvious reading of
// a field called "issuer" is "the name of this service" — which is the
// wrong answer for verification, produces no error, and does nothing at
// all until the verifying side starts honouring the field. Then it means
// a blanket 401 on every route. This Pillar shipped that trap through
// v0.6.0; splitting the fields is what removes it.
//
// A fallback would put it straight back: if an unset ValidIssuers quietly
// meant "require Issuer", then a verify-only service that filled in its
// own name would be back to rejecting everything. So an Issuer without a
// ValidIssuers is a startup error instead — see checkIdentityConfig.
// Refusing to start is a worse outcome than the alternative only if the
// alternative is right; guessing here is wrong roughly half the time, and
// wrong in a way nobody sees until deploy day.

// checkIdentityConfig rejects a configuration whose signing and verifying
// halves have not both been stated.
//
// The interesting case is Issuer set with ValidIssuers empty. That is not
// obviously wrong — it is what every configuration written before the two
// were separated looks like — but it is ambiguous, and the two readings
// differ by whether the service accepts anything at all. So it is refused
// with both answers spelled out, once, at startup.
func checkIdentityConfig(cfg Config) error {
	for i, iss := range cfg.ValidIssuers {
		if iss == "" {
			return fmt.Errorf("auth: valid_issuers[%d] is empty; an empty issuer matches no token "+
				"(a token with no iss claim is rejected outright), so this would refuse every "+
				"request — remove the entry, or drop valid_issuers to accept any issuer", i)
		}
	}
	for i, aud := range cfg.ValidAudiences {
		if aud == "" {
			return fmt.Errorf("auth: valid_audiences[%d] is empty; an empty audience matches no "+
				"token, so this would refuse every request — remove the entry, or drop "+
				"valid_audiences to accept any audience", i)
		}
	}

	if cfg.Issuer != "" && len(cfg.ValidIssuers) == 0 {
		return fmt.Errorf(
			"auth: issuer is %q but valid_issuers is empty. issuer only stamps the tokens this "+
				"service signs; it no longer decides what this service accepts. Say which you mean:\n"+
				"  - it signs and verifies its own tokens: add valid_issuers: [%q]\n"+
				"  - it only verifies another service's tokens: clear issuer and set valid_issuers "+
				"to that service's issuer\n"+
				"  - it only signs and never verifies: add valid_issuers: [%q] — it is never consulted",
			cfg.Issuer, cfg.Issuer, cfg.Issuer)
	}
	if len(cfg.Audience) > 0 && len(cfg.ValidAudiences) == 0 {
		return fmt.Errorf(
			"auth: audience is %v but valid_audiences is empty. audience only stamps the tokens "+
				"this service signs; it no longer decides what this service accepts. Add "+
				"valid_audiences naming the audiences this service answers to — usually its own "+
				"name — or drop audience if tokens are not addressed to anyone in particular",
			cfg.Audience)
	}
	return nil
}

// checkIssuer enforces ValidIssuers against a parsed token.
//
// It mirrors jwt/v5's own verifyIssuer exactly, so a single-entry
// ValidIssuers behaves the same as jwt.WithIssuer would: a missing "iss"
// fails as a missing required claim, and a present but unlisted one fails
// as an invalid issuer. Both sentinels are returned unwrapped so
// errors.Is keeps working for callers that discriminate on them.
//
// This is done here rather than handed to the parser only because jwt/v5
// has no multi-issuer parser option. ValidAudiences needs no equivalent:
// jwt.WithAudience already takes a list and accepts a token carrying any
// one of them, which is the semantics wanted, so parse passes it straight
// through.
func (j *JWT) checkIssuer(claims *Claims) error {
	if len(j.cfg.ValidIssuers) == 0 {
		return nil
	}
	if claims.Issuer == "" {
		return fmt.Errorf("iss claim is required: %w", jwt.ErrTokenRequiredClaimMissing)
	}
	if !slices.Contains(j.cfg.ValidIssuers, claims.Issuer) {
		return jwt.ErrTokenInvalidIssuer
	}
	return nil
}
