package auth

import (
	"context"
	"errors"
	"time"

	aerrors "github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/log"
)

// ClaimsLoader re-reads a user's current state when their session is
// refreshed. Returning an error aborts the refresh, which is how a
// disabled or deleted account stops getting new access tokens.
//
// Without a loader, Refresh copies the metadata out of the presented
// refresh token, so a role granted at login survives every rotation —
// a user demoted an hour ago keeps the old role for as long as they keep
// refreshing. Register one whenever metadata carries authorization data.
type ClaimsLoader func(ctx context.Context, userID string) (map[string]any, error)

// Refresh validates a refresh token and rotates it: the presented token is
// consumed and a brand-new pair is returned. This is the mainstream
// refresh-token rotation flow described in RFC 9700 (OAuth 2.0 Security
// Best Current Practice).
//
// Presenting a token that was already consumed is treated as a compromise
// signal, not a retry: the legitimate client and an attacker cannot both
// hold a usable copy, so the entire token family is revoked and both are
// forced to re-authenticate. ErrRefreshReused is returned in that case.
//
// A Store is required — without one there is nowhere to record that a
// token was spent, so there is no rotation and no replay detection.
//
// With RefreshReuseGrace set, a token presented again within that window of
// its first spend is answered with another fresh pair of the same family
// instead — see that field for why. Past the window the strict rule above
// applies unchanged.
//
// The client contract that follows is strict, and worth handing to whoever
// writes the client: persist the returned pair before acting on it, and
// treat any refresh failure as "re-authenticate", never as "retry with the
// old token". A retry after a response was lost in flight is
// indistinguishable from a replay, and is answered the same way — by
// ending the session. That is the deliberate trade rotation makes, and it
// is why concurrent refreshes from one client must be serialized.
func (j *JWT) Refresh(ctx context.Context, refreshToken string) (*TokenPair, error) {
	if j.store == nil {
		return nil, ErrNoStore
	}

	claims, err := j.ParseRefresh(refreshToken)
	if err != nil {
		return nil, err
	}
	if claims.ID == "" {
		return nil, ErrTokenInvalid
	}

	// Cheap read-only rejection of a session that is already dead. This is
	// not the authoritative check — that one runs after the consume — but
	// it bounds the work a replayed token can cause: the first replay
	// revokes the family, and every replay after it stops here instead of
	// reaching the loader below.
	revoked, err := j.revoked(ctx, claims.SessionID, claims.UserID, claimsIssuedAt(claims))
	if err != nil {
		return nil, err
	}
	if revoked {
		return nil, ErrTokenRevoked
	}

	// Reload user state before spending the token. The loader reaches out
	// to the application's own storage, so it is the most likely step to
	// fail transiently — and a failure after the token was consumed leaves
	// the client holding a spent token with no replacement, turning its
	// retry into a replay that tears the session down. Nothing here needs
	// the stored record: the user id is signed into the claims.
	metadata := claims.Metadata
	if j.loader != nil {
		if metadata, err = j.loader(ctx, claims.UserID); err != nil {
			return nil, err
		}
	}

	rec, err := j.store.ConsumeRefresh(ctx, claims.ID)
	switch {
	case isSentinel(err, ErrRefreshReused):
		if !j.withinReuseGrace(rec, time.Now()) {
			j.revokeFamilyOnReuse(ctx, rec)
			return nil, ErrRefreshReused
		}
		// The same client racing itself. Fall through and mint another
		// pair: every check below still runs, so a session revoked in the
		// meantime is refused all the same.
		if j.logger != nil {
			j.logger.Info(ctx, "refresh token reused within grace; issuing a new pair",
				log.F("user_id", rec.UserID),
				log.F("session_id", rec.FamilyID),
				log.F("jti", rec.JTI),
				log.F("since_first_use_ms", time.Since(rec.UsedAt).Milliseconds()))
		}
	case isSentinel(err, ErrRefreshUnknown):
		return nil, ErrRefreshUnknown
	case err != nil:
		return nil, err
	}

	// The record is the authority on who the token belongs to. A mismatch
	// means the signed claims and the stored state disagree, which should
	// be impossible; refuse rather than pick one.
	if rec.UserID != claims.UserID {
		return nil, ErrTokenInvalid
	}

	// Re-check against the stored record. The pre-check above ran before
	// the loader, so a session revoked while the loader was in flight would
	// otherwise still get a fresh pair handed to it — which is exactly the
	// window "sign out everywhere" is supposed to close.
	revoked, err = j.revoked(ctx, rec.FamilyID, rec.UserID, rec.IssuedAt)
	if err != nil {
		return nil, err
	}
	if revoked {
		return nil, ErrTokenRevoked
	}

	// The session keeps the policy it was opened under. Resolving it from
	// the record rather than the defaults is what stops a CLI session from
	// silently collapsing to the browser window on its first rotation.
	//
	// A policy that has since been removed from the config is reported as a
	// 401, not as the internal error lookup returns: the same condition is a
	// programming mistake at issue time but an ordinary end-of-session here,
	// and a client told "500" would keep retrying a session that can never
	// come back.
	policy, err := j.policies.lookup(rec.ClientID)
	if err != nil {
		return nil, aerrors.Wrap(aerrors.CodeUnauthorized, ErrClientUnregistered.Message(), err)
	}

	familyStart := rec.FamilyIssuedAt
	if familyStart.IsZero() {
		familyStart = rec.IssuedAt
	}
	return j.issuePair(ctx, rec.UserID, metadata, policy, rec.FamilyID, familyStart, time.Now())
}

// Logout revokes the session the given refresh token belongs to. It works
// on a rotated-away token too, so a client that lost track of its latest
// token can still end the session.
//
// Access tokens already handed out for that session stop working as soon
// as the middleware's next revocation check runs, provided a Store is
// configured and revocation checks are enabled.
func (j *JWT) Logout(ctx context.Context, refreshToken string) error {
	if j.store == nil {
		return ErrNoStore
	}
	claims, err := j.ParseRefresh(refreshToken)
	if err != nil {
		return err
	}
	if claims.SessionID == "" {
		return ErrTokenInvalid
	}
	return j.RevokeSession(ctx, claims.SessionID)
}

// RevokeSession ends one session by its id — the "sid" claim, also
// available as Claims.SessionID on any request. Use it to power a
// "sign out this device" list.
func (j *JWT) RevokeSession(ctx context.Context, sessionID string) error {
	if j.store == nil {
		return ErrNoStore
	}
	// The tombstone must outlive every token in the family. RevokeSession
	// is given only an id, so it cannot know which client's policy the
	// session runs under and has to assume the longest — sizing it for the
	// default window would let a 90-day CLI session outlive the record of
	// its own revocation.
	return j.store.RevokeFamily(ctx, sessionID, j.policies.maxRefreshTTL)
}

// RevokeAll invalidates every token issued to a user up to now — the
// "sign out everywhere" switch to run on a password change, a
// credential-stuffing alert, or an account suspension.
//
// Tokens minted in the same second as this call may also be rejected:
// the iat claim has one-second resolution, so the check errs towards
// revoking. Re-issue the user's tokens a second later if you sign them
// straight back in.
func (j *JWT) RevokeAll(ctx context.Context, userID string) error {
	if j.store == nil {
		return ErrNoStore
	}
	// Sized for the longest-lived client, for the same reason as
	// RevokeSession: this marker has to outlast every token it suppresses.
	return j.store.RevokeUserBefore(ctx, userID, time.Now(), j.policies.maxRefreshTTL)
}

// revoked reports whether a session or its user has been revoked.
func (j *JWT) revoked(ctx context.Context, sessionID, userID string, issuedAt time.Time) (bool, error) {
	if sessionID != "" {
		familyRevoked, err := j.store.FamilyRevoked(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if familyRevoked {
			return true, nil
		}
	}
	cutoff, err := j.store.UserRevokedAt(ctx, userID)
	if err != nil {
		return false, err
	}
	return revokedByCutoff(issuedAt, cutoff), nil
}

// withinReuseGrace reports whether a reused token's first spend is recent
// enough to treat the reuse as the client racing itself. A record without
// UsedAt cannot be placed in time and gets no grace.
func (j *JWT) withinReuseGrace(rec RefreshRecord, now time.Time) bool {
	grace := j.cfg.RefreshReuseGrace
	if grace <= 0 || rec.UsedAt.IsZero() {
		return false
	}
	since := now.Sub(rec.UsedAt)
	return since >= 0 && since <= grace
}

// revokeFamilyOnReuse tears down a session whose refresh token was
// replayed. Errors are logged rather than returned: the caller is already
// rejecting the request, and failing to record the revocation must not
// turn into a different, less informative error for the client.
func (j *JWT) revokeFamilyOnReuse(ctx context.Context, rec RefreshRecord) {
	if rec.FamilyID == "" {
		return
	}
	err := j.store.RevokeFamily(ctx, rec.FamilyID, j.policies.maxRefreshTTL)
	if j.logger == nil {
		return
	}
	fields := []log.Field{
		log.F("user_id", rec.UserID),
		log.F("session_id", rec.FamilyID),
		log.F("jti", rec.JTI),
	}
	if err != nil {
		j.logger.Error(ctx, "refresh token reuse detected; failed to revoke session",
			append(fields, log.F("error", err.Error()))...)
		return
	}
	j.logger.Warn(ctx, "refresh token reuse detected; session revoked", fields...)
}

// revokedByCutoff reports whether a token issued at issuedAt falls under a
// user-wide revocation cutoff.
//
// The iat claim has one-second resolution, so a token minted within the
// same second as the cutoff cannot be ordered against it. Such a token is
// treated as revoked: the cost is one needless re-login in a narrow race,
// against leaving alive a token that was meant to be killed.
func revokedByCutoff(issuedAt, cutoff time.Time) bool {
	if cutoff.IsZero() {
		return false
	}
	return !issuedAt.After(cutoff)
}

// isSentinel reports whether err is exactly target, looking through
// wrapping.
//
// This deliberately avoids errors.Is: aether/errors compares by business
// code, so errors.Is(ErrRefreshUnknown, ErrRefreshReused) is true — both
// are CodeUnauthorized. That behaviour is useful at the response layer and
// useless for control flow here, where telling an unrecognized token apart
// from a replayed one decides whether a session gets torn down.
func isSentinel(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
