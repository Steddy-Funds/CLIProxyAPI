package auth

import (
	"cmp"
	"context"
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
	givenUpKey       = "given_up"
	givenUpReasonKey = "reason"
	givenUpSinceKey  = "since"
	givenUpGrantKey  = "grant"
)

const (
	savesAgainAfterMakingWay = 5
	pauseAfterMakingWay      = 100 * time.Millisecond
)

type givenUpNote struct {
	reason givenUpReason
	since  time.Time
	grant  string
}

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
	note, isMineToSave := m.noteGivingUp(authID, time.Now())
	if isMineToSave {
		go m.saveGivenUp(context.Background(), authID)
	}
	return note.reason, note.since
}

func whyGivenUp(auth *Auth, known givenUpNote, now time.Time) givenUpReason {
	if reason := whyGivenUpNow(auth, now); reason != "" {
		return reason
	}
	if !isAuthDisabled(auth) && known.isSignInStillNeeded(auth) {
		return signInNeeded
	}
	return ""
}

func (n givenUpNote) isSignInStillNeeded(auth *Auth) bool {
	return isLogin(auth) && grantInUse(auth) != "" && n.isAbout(signInNeeded, grantInUse(auth))
}

func isLogin(auth *Auth) bool {
	return auth != nil && auth.Metadata != nil && auth.AuthKind() != AuthKindAPIKey && isLoginProvider(canonicalSchedulingProvider(auth.Provider))
}

func whyGivenUpNow(auth *Auth, now time.Time) givenUpReason {
	if !isLogin(auth) {
		return ""
	}
	if reason := whyHeld(auth); reason != "" {
		return reason
	}
	if !isAuthDisabled(auth) && isSignInRefused(auth, now) {
		return signInNeeded
	}
	return ""
}

func whyHeld(auth *Auth) givenUpReason {
	switch {
	case !isAuthDisabled(auth):
		return ""
	case hasClaudeAccountOnHoldDisabled(auth):
		return accountOnHold
	case hasAntigravityTOSViolation(auth):
		return againstTerms
	}
	return ""
}

func isSignInRefused(auth *Auth, now time.Time) bool {
	return hasUnauthorizedAuthFailure(auth) || auth.RequiresSignIn && !auth.HasValidAccessToken(now)
}

func (m *Manager) noteResult(ctx context.Context, auth *Auth, served bool, now time.Time) {
	if served && !isAuthDisabled(auth) && !isSignInRefused(auth, now) {
		delete(auth.Metadata, givenUpKey)
		delete(m.givenUp, auth.ID)
		return
	}
	if _, isSaved := m.noteGivingUpLocked(auth.ID, now); !isSaved {
		go m.rememberGivingUp(ctx, auth.ID, now)
	}
}

func (m *Manager) noteGivingUpLocked(authID string, now time.Time) (note givenUpNote, isSaved bool) {
	auth := m.auths[authID]
	if auth == nil {
		return givenUpNote{}, true
	}
	grant, saved := grantInUse(auth), savedNote(auth)
	known, isKnown := m.givenUp[authID]
	if !isKnown || known.grant != grant {
		known = saved
	}
	reason := whyGivenUp(auth, known, now)
	if reason == "" && known.isSignInStillNeeded(auth) {
		return givenUpNote{}, true
	}
	if reason == "" && !hasSavedNote(auth) {
		delete(m.givenUp, authID)
		return givenUpNote{}, true
	}
	note = givenUpNote{reason, now.UTC().Truncate(time.Second), grant}
	if known.isAbout(reason, grant) {
		note.since = known.since
	}
	if m.givenUp == nil {
		m.givenUp = map[string]givenUpNote{}
	}
	m.givenUp[authID] = note
	return note, reason != "" && saved == note
}

func (m *Manager) rememberGivingUp(ctx context.Context, authID string, now time.Time) givenUpNote {
	note, isMineToSave := m.noteGivingUp(authID, now)
	if isMineToSave {
		m.saveGivenUp(ctx, authID)
	}
	return note
}

func (m *Manager) noteGivingUp(authID string, now time.Time) (note givenUpNote, isMineToSave bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	note, isSaved := m.noteGivingUpLocked(authID, now)
	_, isSaving := m.askedToSaveGivenUp[authID]
	if !isSaved {
		m.askToSaveGivenUpLocked(authID, now)
	}
	return note, !isSaved && !isSaving
}

func (m *Manager) saveGivenUp(ctx context.Context, authID string) {
	if ctx == nil {
		ctx = context.Background()
	}
	madeWay := 0
	for asked := m.takeAskedSave(authID); !asked.IsZero(); asked = m.takeAskedSave(authID) {
		saving, stop := context.WithCancel(withMetadataPersistContext(WithoutSkipPersist(context.WithoutCancel(ctx))))
		m.saveGivenUpOnce(saving, stop, authID, asked)
		hadToMakeWay := saving.Err() != nil
		stop()
		if !hadToMakeWay || madeWay == savesAgainAfterMakingWay {
			madeWay = 0
			continue
		}
		madeWay++
		time.Sleep(pauseAfterMakingWay)
		m.mu.Lock()
		if isAskedAnew := !m.askedToSaveGivenUp[authID].IsZero(); isAskedAnew {
			madeWay = 0
		} else {
			m.askToSaveGivenUpLocked(authID, asked)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) askToSaveGivenUpLocked(authID string, now time.Time) {
	if m.askedToSaveGivenUp == nil {
		m.askedToSaveGivenUp = map[string]time.Time{}
	}
	m.askedToSaveGivenUp[authID] = now
}

func (m *Manager) takeAskedSave(authID string) (asked time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if asked = m.askedToSaveGivenUp[authID]; asked.IsZero() {
		delete(m.askedToSaveGivenUp, authID)
	} else {
		m.askedToSaveGivenUp[authID] = time.Time{}
	}
	return asked
}

func (m *Manager) saveGivenUpOnce(saving context.Context, makeWay context.CancelFunc, authID string, now time.Time) {
	releaseMutation, err := m.lockAuthMutationWithPersistCancel(saving, authID, makeWay)
	if err != nil {
		return
	}
	defer releaseMutation()
	releaseSaveGate, ok := m.acquireMetadataSaveGate(saving, makeWay)
	if !ok {
		return
	}
	defer releaseSaveGate()
	m.mu.Lock()
	note, isSaved := m.noteGivingUpLocked(authID, now)
	auth := m.auths[authID].Clone()
	m.mu.Unlock()
	if isSaved {
		return
	}
	inFile, ok := asItsFileHasIt(auth, note.reason)
	if !ok || saving.Err() != nil {
		return
	}
	putNote(inFile, note)
	if err := m.persist(saving, inFile); err != nil {
		if saving.Err() == nil {
			log.WithField("auth_index", auth.Index).Warn("key budgets: why a login was given up couldn't be saved yet, so a restart now forgets since when")
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if live := m.auths[authID]; live != nil && live.Metadata != nil && live.RegistrationEpoch == auth.RegistrationEpoch {
		putNote(live, note)
		if m.givenUp[authID].reason == "" {
			delete(m.givenUp, authID)
		}
	}
}

func asItsFileHasIt(auth *Auth, reason givenUpReason) (*Auth, bool) {
	path := auth.Attributes[AttributePath]
	isNotInAFileYet := path == "" && auth.Storage != nil
	if isNotInAFileYet || auth.CodexRefreshPatch.Pending() {
		return nil, false
	}
	inFile := auth.Clone()
	inFile.Storage, inFile.CodexRefreshPatch = nil, nil
	if path == "" {
		return inFile, true
	}
	content, err := readAuthSnapshotFileFunc(path)
	if err != nil {
		return nil, false
	}
	inFile.Metadata = nil
	if json.Unmarshal(content, &inFile.Metadata) != nil || inFile.Metadata == nil {
		return nil, false
	}
	inFile.Disabled, _ = ParseCredentialBool(inFile.Metadata["disabled"])
	hold := whyHeld(&Auth{Provider: inFile.Provider, Disabled: inFile.Disabled, Metadata: inFile.Metadata})
	isSameHold := hold == reason || hold == "" && reason == signInNeeded
	isSameLogin := grantInUse(inFile) == grantInUse(auth) && !secretGrantChanged(auth, inFile)
	return inFile, isSameHold && isSameLogin
}

func (n givenUpNote) isAbout(reason givenUpReason, grant string) bool {
	return n.reason == reason && n.grant == grant && !n.since.IsZero()
}

func putNote(auth *Auth, note givenUpNote) {
	if note.reason == "" {
		delete(auth.Metadata, givenUpKey)
		return
	}
	auth.Metadata[givenUpKey] = map[string]any{
		givenUpReasonKey: string(note.reason), givenUpSinceKey: note.since.Format(time.RFC3339), givenUpGrantKey: note.grant,
	}
}

func hasSavedNote(auth *Auth) bool {
	_, saved := auth.Metadata[givenUpKey]
	return saved
}

func savedNote(auth *Auth) givenUpNote {
	saved, _ := auth.Metadata[givenUpKey].(map[string]any)
	reason, _ := saved[givenUpReasonKey].(string)
	sinceText, _ := saved[givenUpSinceKey].(string)
	grant, _ := saved[givenUpGrantKey].(string)
	since, err := time.Parse(time.RFC3339, sinceText)
	if err != nil {
		return givenUpNote{}
	}
	return givenUpNote{givenUpReason(reason), since.UTC(), grant}
}

func grantInUse(auth *Auth) string {
	if IsCodexUseSIWC(auth) {
		return OAuthGrantFingerprint(authSIWCTokenField(auth, "access_token"), authSIWCTokenField(auth, "refresh_token"), "", "")
	}
	accessToken, refreshToken := cmp.Or(authAccessToken(auth), AntigravityAccessToken(auth)), cmp.Or(authRefreshToken(auth), AntigravityRefreshGrant(auth))
	return OAuthGrantFingerprint(accessToken, refreshToken, "", "")
}
