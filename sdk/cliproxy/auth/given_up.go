package auth

import (
	"cmp"
	"context"
	"time"

	log "github.com/sirupsen/logrus"
)

type givenUpReason string

const (
	signInNeeded  givenUpReason = "sign_in"
	accountOnHold givenUpReason = "account_on_hold"
	againstTerms  givenUpReason = "terms"
)

const (
	givenUpKey       = "given_up"
	givenUpReasonKey = "reason"
	givenUpSinceKey  = "since"
	givenUpGrantKey  = "grant"
)

func (m *Manager) LoginNeedsSignInSince(authID string) (since time.Time, needed bool) {
	reason, since := m.givenUpSince(authID)
	if reason != signInNeeded {
		return time.Time{}, false
	}
	return since, true
}

func (m *Manager) LoginHeldByProvider(authID string) (reason string, since time.Time, held bool) {
	switch why, since := m.givenUpSince(authID); why {
	case accountOnHold, againstTerms:
		return string(why), since, true
	}
	return "", time.Time{}, false
}

func (m *Manager) givenUpSince(authID string) (givenUpReason, time.Time) {
	if m == nil {
		return "", time.Time{}
	}
	now := time.Now()
	m.rememberGivingUp(context.Background(), authID, now)
	m.mu.RLock()
	defer m.mu.RUnlock()
	auth := m.auths[authID]
	reason := whyGivenUp(auth, now)
	if reason == "" {
		return "", time.Time{}
	}
	_, since := givenUpNote(auth)
	return reason, since
}

func whyGivenUp(auth *Auth, now time.Time) givenUpReason {
	if reason := whyGivenUpNow(auth, now); reason != "" {
		return reason
	}
	if auth != nil && !isAuthDisabled(auth) && noteTells(auth, signInNeeded) {
		return signInNeeded
	}
	return ""
}

func whyGivenUpNow(auth *Auth, now time.Time) givenUpReason {
	switch {
	case auth == nil || auth.Metadata == nil || auth.AuthKind() == AuthKindAPIKey || !isLoginProvider(canonicalSchedulingProvider(auth.Provider)):
		return ""
	case hasClaudeAccountOnHoldDisabled(auth):
		return accountOnHold
	case hasAntigravityTOSViolation(auth):
		return againstTerms
	case !isAuthDisabled(auth) && isSignInRefused(auth, now):
		return signInNeeded
	}
	return ""
}

func isSignInRefused(auth *Auth, now time.Time) bool {
	return hasUnauthorizedAuthFailure(auth) || auth.RequiresSignIn && !auth.HasValidAccessToken(now)
}

func (m *Manager) rememberGivingUp(ctx context.Context, authID string, now time.Time) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	remembered := isNoteUpToDate(m.auths[authID], now)
	m.mu.RUnlock()
	if remembered {
		return
	}
	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[authID]
	if isNoteUpToDate(auth, now) {
		return
	}
	if err := m.persistLocked(WithoutSkipPersist(context.WithoutCancel(ctx)), auth); err != nil {
		log.WithField("auth_index", auth.Index).Warn("key budgets: why a login was given up couldn't be saved, so a restart forgets since when")
	}
}

func isNoteUpToDate(auth *Auth, now time.Time) bool {
	if auth == nil || auth.Metadata == nil {
		return true
	}
	reason := whyGivenUpNow(auth, now)
	if _, noted := auth.Metadata[givenUpKey]; !noted {
		return reason == ""
	}
	return noteTells(auth, cmp.Or(reason, signInNeeded))
}

func updateGivenUpNote(ctx context.Context, auth *Auth, now time.Time) {
	if shouldSkipPersist(ctx) || isNoteUpToDate(auth, now) {
		return
	}
	reason := whyGivenUpNow(auth, now)
	if reason == "" {
		delete(auth.Metadata, givenUpKey)
		return
	}
	note := map[string]any{givenUpReasonKey: string(reason), givenUpSinceKey: now.UTC().Format(time.RFC3339)}
	if reason == signInNeeded {
		note[givenUpGrantKey] = grantInUse(auth)
	}
	auth.Metadata[givenUpKey] = note
}

func forgetRefusedSignIn(auth *Auth, now time.Time) {
	if reason, _ := givenUpNote(auth); reason == signInNeeded && !isSignInRefused(auth, now) {
		delete(auth.Metadata, givenUpKey)
	}
}

func noteTells(auth *Auth, reason givenUpReason) bool {
	noted, since := givenUpNote(auth)
	return noted == reason && !since.IsZero() && (reason != signInNeeded || noteText(auth, givenUpGrantKey) == grantInUse(auth))
}

func givenUpNote(auth *Auth) (givenUpReason, time.Time) {
	since, err := time.Parse(time.RFC3339, noteText(auth, givenUpSinceKey))
	if err != nil {
		return "", time.Time{}
	}
	return givenUpReason(noteText(auth, givenUpReasonKey)), since
}

func noteText(auth *Auth, key string) string {
	note, _ := auth.Metadata[givenUpKey].(map[string]any)
	text, _ := note[key].(string)
	return text
}

func grantInUse(auth *Auth) string {
	refreshToken := authRefreshToken(auth)
	if IsCodexUseSIWC(auth) {
		refreshToken = authSIWCTokenField(auth, "refresh_token")
	}
	return OAuthGrantFingerprint(authAccessToken(auth), refreshToken, "", "")
}
