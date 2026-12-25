package auth

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

type givenUpReason string

const (
	signInNeeded  givenUpReason = "sign_in"
	accountOnHold givenUpReason = "account_on_hold"
	againstTerms  givenUpReason = "terms"
)

const (
	givenUpKey        = "given_up"
	givenUpReasonKey  = "reason"
	givenUpSinceKey   = "since"
	givenUpGrantKey   = "grant"
	givenUpUnsavedKey = "unsaved"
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
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[authID]
	reason := whyGivenUp(auth, now)
	if reason == "" {
		return "", time.Time{}
	}
	if !noteTells(auth, reason) {
		noteGivingUp(auth, reason, now)
		markNoteUnsaved(auth)
	}
	_, since := givenUpNote(auth)
	return reason, since
}

func whyGivenUp(auth *Auth, now time.Time) givenUpReason {
	if reason := whyGivenUpNow(auth, now); reason != "" {
		return reason
	}
	if !isAuthDisabled(auth) && isSignInStillNeeded(auth) {
		return signInNeeded
	}
	return ""
}

func isSignInStillNeeded(auth *Auth) bool {
	return isLogin(auth) && noteTells(auth, signInNeeded) && grantInUse(auth) != ""
}

func isLogin(auth *Auth) bool {
	return auth != nil && auth.Metadata != nil && auth.AuthKind() != AuthKindAPIKey && isLoginProvider(canonicalSchedulingProvider(auth.Provider))
}

func whyGivenUpNow(auth *Auth, now time.Time) givenUpReason {
	switch {
	case !isLogin(auth):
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
	saving, stop := context.WithCancel(withMetadataPersistContext(WithoutSkipPersist(context.WithoutCancel(ctx))))
	defer stop()
	releaseMutation, err := m.lockAuthMutationWithPersistCancel(saving, authID, stop)
	if err != nil {
		return
	}
	defer releaseMutation()
	releaseSaveGate, ok := m.acquireMetadataSaveGate(saving, stop)
	if !ok {
		return
	}
	defer releaseSaveGate()
	m.mu.RLock()
	loaded := m.auths[authID].Clone()
	m.mu.RUnlock()
	if isNoteUpToDate(loaded, now) || isFileChangedSinceLoaded(loaded) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[authID]
	if isNoteUpToDate(auth, now) {
		return
	}
	if err := m.persistLocked(saving, auth); err != nil && saving.Err() == nil {
		log.WithField("auth_index", auth.Index).Warn("key budgets: why a login was given up couldn't be saved yet, so a restart now forgets since when")
	}
}

func isFileChangedSinceLoaded(auth *Auth) bool {
	path := auth.Attributes[AttributePath]
	if path == "" {
		return false
	}
	onDisk, err := readAuthSnapshotFileFunc(path)
	if err != nil {
		return true
	}
	auth.Metadata["disabled"] = auth.Disabled
	inMemory, err := json.Marshal(auth.Metadata)
	if err != nil {
		return true
	}
	saved, loaded := map[string]any{"disabled": false}, map[string]any{}
	if json.Unmarshal(onDisk, &saved) != nil || json.Unmarshal(inMemory, &loaded) != nil {
		return true
	}
	NormalizeCredentialMetadata(saved)
	NormalizeCredentialMetadata(loaded)
	delete(saved, givenUpKey)
	for key, value := range saved {
		if !reflect.DeepEqual(value, loaded[key]) {
			return true
		}
	}
	return false
}

func isNoteUpToDate(auth *Auth, now time.Time) bool {
	if auth == nil || auth.Metadata == nil {
		return true
	}
	reason := whyGivenUpNow(auth, now)
	if _, noted := auth.Metadata[givenUpKey]; !noted {
		return reason == ""
	}
	if isNoteUnsaved(auth) {
		return false
	}
	if reason == "" {
		return isSignInStillNeeded(auth)
	}
	return noteTells(auth, reason)
}

func updateGivenUpNote(ctx context.Context, auth *Auth, now time.Time) {
	if shouldSkipPersist(ctx) || isNoteUpToDate(auth, now) {
		return
	}
	reason := whyGivenUpNow(auth, now)
	if reason == "" && isSignInStillNeeded(auth) {
		reason = signInNeeded
	}
	if reason == "" {
		delete(auth.Metadata, givenUpKey)
		return
	}
	noteGivingUp(auth, reason, now)
}

func noteGivingUp(auth *Auth, reason givenUpReason, now time.Time) {
	since := now
	if noteTells(auth, reason) {
		_, since = givenUpNote(auth)
	}
	note := map[string]any{givenUpReasonKey: string(reason), givenUpSinceKey: since.UTC().Format(time.RFC3339)}
	if reason == signInNeeded {
		note[givenUpGrantKey] = grantInUse(auth)
	}
	auth.Metadata[givenUpKey] = note
}

func isNoteUnsaved(auth *Auth) bool {
	note, _ := auth.Metadata[givenUpKey].(map[string]any)
	return note[givenUpUnsavedKey] == true
}

func markNoteUnsaved(auth *Auth) {
	if note, _ := auth.Metadata[givenUpKey].(map[string]any); note != nil {
		note = maps.Clone(note)
		note[givenUpUnsavedKey] = true
		auth.Metadata[givenUpKey] = note
	}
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
	accessToken, refreshToken := cmp.Or(authAccessToken(auth), AntigravityAccessToken(auth)), cmp.Or(authRefreshToken(auth), AntigravityRefreshGrant(auth))
	if IsCodexUseSIWC(auth) {
		refreshToken = authSIWCTokenField(auth, "refresh_token")
	}
	return OAuthGrantFingerprint(accessToken, refreshToken, "", "")
}
