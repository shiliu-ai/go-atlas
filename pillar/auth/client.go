package auth

import (
	"fmt"
	"time"
)

// ClientConfig gives one client its own session lifetimes.
//
// Different clients deserve different windows. A browser is a shared,
// long-lived surface someone else may sit down at, so its session is
// short. A CLI or connector is a deliberate per-machine authorization
// kept in the OS keychain, installed once and expected to keep working —
// a user who does not reach for the tool for a week should not come back
// to a broken connection they did nothing to cause.
//
// This is how the mainstream identity providers model it too: lifetimes
// hang off the registered client (Keycloak's per-client session
// overrides, Auth0's per-application refresh lifetimes, Okta's
// client-scoped policies) rather than being passed in at each call site.
// Keeping the policy in configuration means an operator can retune a
// client's session length without a deploy, and — more importantly — that
// it cannot be forgotten at one of several issuing call sites and
// silently demote a session to the default window.
//
// Unset fields inherit the top-level values.
type ClientConfig struct {
	// ID is the client identifier passed to WithClient. Required.
	ID string `mapstructure:"id"`
	// RefreshExpire is this client's refresh token lifetime, renewed on
	// each rotation. Inherits the top-level refresh_expire when unset.
	RefreshExpire time.Duration `mapstructure:"refresh_expire"`
	// RefreshAbsoluteExpire caps the total lifetime of one of this
	// client's sessions however often it rotates. Inherits the top-level
	// value when unset; set to a negative value to disable the cap for
	// this client alone.
	RefreshAbsoluteExpire time.Duration `mapstructure:"refresh_absolute_expire"`
}

// sessionPolicy is one resolved set of lifetimes: what a token minted
// under it gets, after inheritance has been applied.
type sessionPolicy struct {
	// clientID is empty for the default policy. It is recorded on the
	// refresh token's Store record so rotation resolves the same policy.
	clientID string
	// refreshExpire is the lifetime of a single refresh token.
	refreshExpire time.Duration
	// absoluteExpire caps the session as a whole; 0 means uncapped.
	absoluteExpire time.Duration
}

// policySet holds the default policy plus every registered client.
type policySet struct {
	def      *sessionPolicy
	byClient map[string]*sessionPolicy
	// maxRefreshTTL is the longest a single refresh token minted by any
	// policy can live. Revocation tombstones must outlive the tokens they
	// suppress, and with per-client windows the default window is no
	// longer that bound: a tombstone sized for a 7-day browser session
	// would expire while a 90-day CLI token was still valid, quietly
	// bringing a revoked session back to life.
	//
	// Note this is the largest refreshExpire, not the largest
	// absoluteExpire: the absolute cap only ever shortens a token's
	// expiry, so no token outlives its policy's refresh window.
	maxRefreshTTL time.Duration
}

// buildPolicies resolves the configured clients, applying inheritance and
// rejecting the combinations that would quietly do something other than
// what the configuration says.
func buildPolicies(cfg Config) (*policySet, error) {
	def := &sessionPolicy{
		refreshExpire:  cfg.RefreshExpire,
		absoluteExpire: cfg.RefreshAbsoluteExpire,
	}
	set := &policySet{
		def:           def,
		byClient:      make(map[string]*sessionPolicy, len(cfg.Clients)),
		maxRefreshTTL: def.refreshExpire,
	}

	for i, cc := range cfg.Clients {
		if cc.ID == "" {
			return nil, fmt.Errorf("auth: clients[%d]: id is required", i)
		}
		if _, dup := set.byClient[cc.ID]; dup {
			return nil, fmt.Errorf("auth: duplicate client id %q", cc.ID)
		}
		if cc.RefreshExpire < 0 {
			return nil, fmt.Errorf("auth: client %q: refresh_expire must be positive, got %s",
				cc.ID, cc.RefreshExpire)
		}

		policy := &sessionPolicy{clientID: cc.ID, refreshExpire: cc.RefreshExpire}
		if policy.refreshExpire == 0 {
			policy.refreshExpire = def.refreshExpire
		}

		// A cap the client chose for itself is honoured as written, even
		// when it is shorter than the refresh window — that combination is
		// how you express "sessions end hard at N regardless". A cap it
		// merely inherited is different: see below.
		inherited := false
		switch {
		case cc.RefreshAbsoluteExpire == 0:
			policy.absoluteExpire = def.absoluteExpire
			inherited = true
		case cc.RefreshAbsoluteExpire < 0:
			policy.absoluteExpire = 0 // explicitly uncapped
		default:
			policy.absoluteExpire = cc.RefreshAbsoluteExpire
		}

		// The trap this whole check exists for: a client asks for a 90-day
		// window, says nothing about the cap, inherits the 30-day default,
		// and gets 30 days with no complaint from anywhere. The config
		// reads one way and the tokens behave another. Refuse, and name the
		// field to set.
		if inherited && policy.absoluteExpire > 0 && policy.refreshExpire > policy.absoluteExpire {
			return nil, fmt.Errorf(
				"auth: client %q: refresh_expire (%s) is longer than the inherited refresh_absolute_expire (%s) "+
					"and would be silently capped to it — set refresh_absolute_expire on this client too",
				cc.ID, policy.refreshExpire, policy.absoluteExpire)
		}
		if cfg.AccessExpire > policy.refreshExpire {
			return nil, fmt.Errorf("auth: client %q: access_expire (%s) must not exceed refresh_expire (%s)",
				cc.ID, cfg.AccessExpire, policy.refreshExpire)
		}

		set.byClient[cc.ID] = policy
		if policy.refreshExpire > set.maxRefreshTTL {
			set.maxRefreshTTL = policy.refreshExpire
		}
	}
	return set, nil
}

// lookup resolves a client id to its policy. An empty id selects the
// default.
//
// An unregistered id is an error rather than a fall back to the default:
// falling back would hand a client the short browser window it was
// explicitly configured out of, which is exactly the silent demotion this
// design exists to prevent, and a typo in a client id would never surface.
func (s *policySet) lookup(clientID string) (*sessionPolicy, error) {
	if clientID == "" {
		return s.def, nil
	}
	policy, ok := s.byClient[clientID]
	if !ok {
		return nil, fmt.Errorf("auth: no session policy registered for client %q; add it under auth.clients", clientID)
	}
	return policy, nil
}

// HasClient reports whether a session policy is registered for clientID.
//
// A service that always issues one class of session under a named client
// should check this at startup. Otherwise the first mismatch between the
// id in the code and the id in auth.clients surfaces as a failed login
// for one class of user, long after deploy and nowhere near the config
// that caused it.
func (j *JWT) HasClient(clientID string) bool {
	_, ok := j.policies.byClient[clientID]
	return ok
}

// resolve picks the policy for one issuance.
//
// An empty id reaches lookup only when no option was passed. WithClient
// called with an empty string is a caller bug — almost always a variable
// that was not populated — and resolving it to the defaults would hand the
// session the short window it was meant to be configured out of, without a
// word anywhere. That is the silent demotion this whole design exists to
// prevent, so it is refused instead.
func (s *policySet) resolve(o issueOptions) (*sessionPolicy, error) {
	if o.clientSet && o.clientID == "" {
		return nil, fmt.Errorf("auth: WithClient was given an empty client id — omit the option to issue under the defaults")
	}
	return s.lookup(o.clientID)
}

// IssueOption adjusts how one token pair is issued.
type IssueOption func(*issueOptions)

type issueOptions struct {
	clientID string
	// clientSet distinguishes "WithClient was not passed" from
	// "WithClient was passed an empty id". See resolve.
	clientSet bool
}

// WithClient issues the pair under the session policy registered for
// clientID under auth.clients, instead of the top-level defaults.
//
// The client id is recorded with the refresh token, so every later
// rotation through Refresh resolves the same policy without the caller
// having to remember to pass this again.
func WithClient(clientID string) IssueOption {
	return func(o *issueOptions) { o.clientID, o.clientSet = clientID, true }
}
