package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type loginFile struct {
	Store
	saved  *Auth
	saves  int
	refuse func(context.Context) error
}

func (f *loginFile) Save(ctx context.Context, auth *Auth) (string, error) {
	if f.refuse != nil {
		if err := f.refuse(ctx); err != nil {
			return "", err
		}
	}
	f.saved = auth.Clone()
	f.saved.Metadata["disabled"] = auth.Disabled
	f.saves++
	return auth.ID, nil
}

func (f *loginFile) List(context.Context) ([]*Auth, error) {
	return nil, nil
}

func (f *loginFile) loaded(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(f, nil, nil)
	auth := &Auth{ID: f.saved.ID, Provider: f.saved.Provider, Status: StatusActive, Attributes: f.saved.Attributes, Metadata: CloneMetadata(f.saved.Metadata)}
	if off, _ := auth.Metadata["disabled"].(bool); off {
		auth.Disabled, auth.Status = true, StatusDisabled
	}
	if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *loginFile) noteIsFrom(t *testing.T, since time.Time) {
	t.Helper()
	note, ok := f.saved.Metadata[givenUpKey].(map[string]any)
	if !ok {
		t.Fatalf("no note in the login's file: %v", f.saved.Metadata)
	}
	note[givenUpSinceKey] = since.Format(time.RFC3339)
}

func madeUpLogin(provider string, change func(*Auth)) *loginFile {
	auth := &Auth{ID: provider + "-anna", Provider: provider, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}, Metadata: map[string]any{
		"access_token": "made-up-token", "refresh_token": "made-up-refresh-token",
	}}
	if change != nil {
		change(auth)
	}
	return &loginFile{saved: auth}
}

func (m *Manager) change(t *testing.T, id string, change func(*Auth)) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	change(m.auths[id])
}

func (m *Manager) isSavingANote(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, isSaving := m.askedToSaveGivenUp[id]
	return isSaving
}

func (m *Manager) waitUntilNoOneSaves(id string) {
	for tooLate := time.Now().Add(10 * time.Second); m.isSavingANote(id); runtime.Gosched() {
		if time.Now().After(tooLate) {
			panic("a login's note is still being saved")
		}
	}
}

func (m *Manager) onceSaved(id string, ask func()) {
	ask()
	m.waitUntilNoOneSaves(id)
}

func (m *Manager) signInNeededOnceSaved(id string) (since time.Time, needed bool) {
	m.onceSaved(id, func() { since, needed = m.LoginNeedsSignInSince(id) })
	return since, needed
}

func (m *Manager) heldOnceSaved(id string) (reason string, since time.Time, held bool) {
	m.onceSaved(id, func() { reason, since, held = m.LoginHeldByProvider(id) })
	return reason, since, held
}

func signedOut(auth *Auth) {
	auth.RequiresSignIn = true
	auth.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
}

func refusedForGood(auth *Auth) {
	auth.Unavailable, auth.Status = true, StatusError
	auth.LastError = &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
}

func switchedOffInTheDashboard(auth *Auth) {
	auth.Disabled, auth.Status = true, StatusDisabled
	auth.Metadata["disabled"] = true
}

func heldByAnthropic(auth *Auth) {
	auth.Disabled, auth.Status = true, StatusDisabled
	persistClaudeAccountOnHoldMetadata(auth)
}

func againstGooglesTerms(auth *Auth) {
	auth.Disabled, auth.Status = true, StatusDisabled
	persistTOSViolationMetadata(auth, nil)
}

func TestWhyTheGatewayGaveUpOnALogin(t *testing.T) {
	both := func(changes ...func(*Auth)) func(*Auth) {
		return func(auth *Auth) {
			for _, change := range changes {
				change(auth)
			}
		}
	}
	for name, test := range map[string]struct {
		provider string
		now      func(*Auth)
		signIn   bool
		held     string
	}{
		"serves":                       {"claude", func(*Auth) {}, false, ""},
		"signed out":                   {"codex", signedOut, true, ""},
		"refused for good":             {"claude", refusedForGood, true, ""},
		"its access token still works": {"codex", func(auth *Auth) { auth.RequiresSignIn = true }, false, ""},
		"used up": {"claude", func(auth *Auth) {
			auth.Unavailable, auth.Status = true, StatusError
			auth.NextRetryAfter = time.Now().Add(time.Hour)
			auth.LastError = &Error{HTTPStatus: http.StatusTooManyRequests}
		}, false, ""},
		"switched off":                {"claude", switchedOffInTheDashboard, false, ""},
		"switched off and signed out": {"claude", both(switchedOffInTheDashboard, signedOut), false, ""},
		"on hold":                     {"claude", heldByAnthropic, false, "account_on_hold"},
		"on hold and signed out":      {"claude", both(heldByAnthropic, signedOut), false, "account_on_hold"},
		"against the terms":           {"antigravity", againstGooglesTerms, false, "terms"},
		"an API key":                  {"claude", both(refusedForGood, func(auth *Auth) { auth.Attributes[AttributeAuthKind] = AuthKindAPIKey }), false, ""},
		"no login of ours":            {"house", refusedForGood, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin(test.provider, nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, test.now)
			before := time.Now().Truncate(time.Second)
			signInSince, signIn := m.signInNeededOnceSaved(id)
			why, heldSince, held := m.heldOnceSaved(id)
			if signIn != test.signIn || why != test.held || held != (test.held != "") {
				t.Fatalf("needs a sign-in: %t, held: %q %t", signIn, why, held)
			}
			firstSeen := func(since time.Time) bool { return !since.Before(before) && !since.After(time.Now()) }
			if firstSeen(signInSince) != signIn || firstSeen(heldSince) != held {
				t.Errorf("since %v, held since %v", signInSince, heldSince)
			}
			wantSaves := 0
			if signIn || held {
				wantSaves = 1
			}
			if file.saves != wantSaves {
				t.Errorf("saved %d times, want %d", file.saves, wantSaves)
			}
		})
	}
	m := madeUpLogin("claude", nil).loaded(t)
	if _, needed := m.signInNeededOnceSaved("made-up"); needed {
		t.Error("a login nobody has")
	}
	if _, _, held := m.heldOnceSaved("made-up"); held {
		t.Error("a login nobody has")
	}
}

func TestSinceWhenStaysWhatItWasAfterARestart(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		provider     string
		gaveUp       func(*Auth)
		sinceIn      func(*Manager, string) (time.Time, bool)
		afterRestart func(*Auth)
	}{
		"signed out, before a call finds it again": {"codex", signedOut, (*Manager).signInNeededOnceSaved, func(*Auth) {}},
		"signed out, found again":                  {"codex", signedOut, (*Manager).signInNeededOnceSaved, signedOut},
		"on hold":                                  {"claude", heldByAnthropic, heldSince, func(*Auth) {}},
		"against the terms":                        {"antigravity", againstGooglesTerms, heldSince, func(*Auth) {}},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin(test.provider, nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, test.gaveUp)
			if _, gaveUp := test.sinceIn(m, id); !gaveUp {
				t.Fatal("the gateway gave up on it")
			}
			file.noteIsFrom(t, longAgo)

			m, file.saves = file.loaded(t), 0
			m.change(t, id, test.afterRestart)
			m.rememberGivingUp(context.Background(), id, time.Now())
			if since, gaveUp := test.sinceIn(m, id); !gaveUp || !since.Equal(longAgo) {
				t.Errorf("%v %t", since, gaveUp)
			}
			if file.saves != 0 {
				t.Errorf("saved %d times with nothing new", file.saves)
			}
		})
	}
}

func heldSince(m *Manager, id string) (time.Time, bool) {
	_, since, held := m.heldOnceSaved(id)
	return since, held
}

func TestWhatEndsANeededSignIn(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	serve := func(t *testing.T, m *Manager, id string) {
		m.MarkResult(context.Background(), Result{AuthID: id, Provider: "claude", Model: budgetModel, Success: true, Options: cliproxyexecutor.Options{}})
	}
	signInAgain := func(t *testing.T, m *Manager, id string) {
		auth, _ := m.GetByID(id)
		auth.Metadata["access_token"], auth.Metadata["refresh_token"] = "a-new-token", "a-new-refresh-token"
		if _, err := m.Update(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
	}
	setOff := func(off bool) func(*testing.T, *Manager, string) {
		return func(t *testing.T, m *Manager, id string) {
			auth, _ := m.GetByID(id)
			auth.Disabled, auth.Status, auth.Metadata["disabled"] = off, StatusActive, off
			if off {
				auth.Status = StatusDisabled
			}
			if _, err := m.Update(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
		}
	}
	type step = func(*testing.T, *Manager, string)
	for name, test := range map[string]struct {
		steps       []step
		needed      bool
		staysInFile bool
	}{
		"nothing happens":                {nil, true, true},
		"a new sign-in":                  {[]step{signInAgain}, false, false},
		"a call it serves":               {[]step{serve}, false, false},
		"switched off by hand":           {[]step{setOff(true)}, false, true},
		"switched off and on again":      {[]step{setOff(true), setOff(false)}, true, true},
		"switched off and a new sign-in": {[]step{setOff(true), signInAgain}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, signedOut)
			m.signInNeededOnceSaved(id)
			file.noteIsFrom(t, longAgo)
			delete(file.saved.Metadata, "expired")
			m = file.loaded(t)
			for _, step := range test.steps {
				step(t, m, id)
			}
			since, needed := m.signInNeededOnceSaved(id)
			if needed != test.needed || needed && !since.Equal(longAgo) {
				t.Errorf("%v %t", since, needed)
			}
			if _, stays := file.saved.Metadata[givenUpKey]; stays != test.staysInFile {
				t.Errorf("in the login's file: %t", stays)
			}
		})
	}
}

func TestALoginRefusedOnceNeedsNoSignIn(t *testing.T) {
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.MarkResult(context.Background(), Result{AuthID: id, Provider: "claude", Model: budgetModel, Error: &Error{HTTPStatus: http.StatusUnauthorized, Message: "401"}})
	if since, needed := m.signInNeededOnceSaved(id); needed {
		t.Errorf("since %v", since)
	}
}

func TestAHoldThatEndedAndCameBackHasANewTime(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", heldByAnthropic)
	m, id := file.loaded(t), file.saved.ID
	m.heldOnceSaved(id)
	file.noteIsFrom(t, longAgo)
	m = file.loaded(t)
	auth, _ := m.GetByID(id)
	auth.Disabled, auth.Status, auth.Metadata["disabled"] = false, StatusActive, false
	clearClaudeAccountOnHoldMetadata(auth)
	if _, err := m.Update(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	if why, _, held := m.heldOnceSaved(id); held {
		t.Fatalf("still held: %s", why)
	}
	m.change(t, id, heldByAnthropic)
	if _, since, held := m.heldOnceSaved(id); !held || since.Equal(longAgo) {
		t.Errorf("%v %t", since, held)
	}
}

func TestAHoldThatEndedAndCameBackBeforeItsFileWasWrittenHasANewTime(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", heldByAnthropic)
	m, id := file.loaded(t), file.saved.ID
	m.heldOnceSaved(id)
	file.noteIsFrom(t, longAgo)
	m = file.loaded(t)
	file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
	m.change(t, id, func(auth *Auth) {
		auth.Disabled, auth.Status, auth.Metadata["disabled"] = false, StatusActive, false
		clearClaudeAccountOnHoldMetadata(auth)
	})
	if why, _, held := m.heldOnceSaved(id); held {
		t.Fatalf("still held: %s", why)
	}
	m.change(t, id, heldByAnthropic)
	if _, since, held := m.heldOnceSaved(id); !held || since.Equal(longAgo) {
		t.Errorf("%v %t", since, held)
	}
}

func TestAnotherSignInBringsItsOwnNote(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	other := madeUpLogin("claude", func(auth *Auth) {
		auth.Metadata["access_token"], auth.Metadata["refresh_token"] = "another-token", "another-refresh-token"
		auth.Metadata[givenUpKey] = map[string]any{
			givenUpReasonKey: string(signInNeeded), givenUpSinceKey: longAgo.Format(time.RFC3339), givenUpGrantKey: grantInUse(auth),
		}
	}).saved
	for name, before := range map[string]func(*Auth){
		"after one that needed a person": refusedForGood,
		"after a hold that ended":        func(auth *Auth) { auth.Metadata[givenUpKey] = "of a hold that ended" },
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, before)
			file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
			m.signInNeededOnceSaved(id)
			file.refuse = nil
			m.change(t, id, func(auth *Auth) {
				auth.Metadata, auth.LastError, auth.Status, auth.Unavailable = CloneMetadata(other.Metadata), nil, StatusActive, false
			})
			if since, needed := m.signInNeededOnceSaved(id); !needed || !since.Equal(longAgo) {
				t.Errorf("%v %t", since, needed)
			}
		})
	}
}

func TestANoteThatIsGoneFromTheFileIsGoneFromMemory(t *testing.T) {
	for name, note := range map[string]any{
		"another shape": "since yesterday",
		"only a time":   map[string]any{givenUpSinceKey: "2026-12-01T08:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", func(auth *Auth) { auth.Metadata[givenUpKey] = note })
			m, id := file.loaded(t), file.saved.ID
			for range 3 {
				if _, needed := m.signInNeededOnceSaved(id); needed {
					t.Error("needs a sign-in")
				}
				if _, stays := m.givenUp[id]; stays || hasSavedNote(file.saved) || file.saves != 1 {
					t.Errorf("stays in memory %t, in the file %t, saved %d times", stays, hasSavedNote(file.saved), file.saves)
				}
			}
		})
	}
}

func TestALoginSwitchedOffBeforeItsNoteIsSavedKeepsItsTime(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
	m.rememberGivingUp(context.Background(), id, longAgo)
	file.refuse = nil
	for _, off := range []bool{true, false} {
		auth, _ := m.GetByID(id)
		auth.Disabled, auth.Status, auth.LastError, auth.Metadata["disabled"] = off, StatusActive, nil, off
		if off {
			auth.Status = StatusDisabled
		}
		if _, err := m.Update(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		if since, needed := m.signInNeededOnceSaved(id); needed == off || needed && !since.Equal(longAgo) {
			t.Errorf("switched off %t: %v %t", off, since, needed)
		}
	}
	if note := savedNote(file.saved); !note.since.Equal(longAgo) {
		t.Errorf("saved %+v", note)
	}
}

func (f *loginFile) onDisk(t *testing.T, change func(map[string]any)) (path string) {
	t.Helper()
	metadata := CloneMetadata(f.saved.Metadata)
	metadata["disabled"] = f.saved.Disabled
	change(metadata)
	path = filepath.Join(t.TempDir(), "login.json")
	writeLogin(t, path, metadata)
	f.saved.Attributes[AttributePath] = path
	return path
}

func writeLogin(t *testing.T, path string, metadata map[string]any) {
	t.Helper()
	content, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyTheNoteChangesInAFileChangedByHand(t *testing.T) {
	for name, test := range map[string]struct {
		change func(map[string]any)
		saves  int
	}{
		"the same":                          {func(map[string]any) {}, 1},
		"switched off by hand":              {func(file map[string]any) { file["disabled"] = true }, 1},
		"switched off in words":             {func(file map[string]any) { file["disabled"] = "true" }, 1},
		"on in words":                       {func(file map[string]any) { file["disabled"] = "false" }, 1},
		"a setting the gateway never saw":   {func(file map[string]any) { file["priority"] = float64(3) }, 1},
		"a setting taken out by hand":       {func(file map[string]any) { delete(file, "email") }, 1},
		"a new sign-in the gateway is late": {func(file map[string]any) { file["access_token"] = "a-new-token" }, 0},
		"held since": {func(file map[string]any) {
			file["disabled"], file[antigravityTOSDisabledReasonKey] = true, claudeAccountOnHoldDisabledReason
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", func(auth *Auth) { auth.Metadata["email"] = "anna@example.com" })
			byHand := map[string]any{}
			file.onDisk(t, func(metadata map[string]any) {
				test.change(metadata)
				for key, value := range metadata {
					byHand[key] = value
				}
			})
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			since, needed := m.signInNeededOnceSaved(id)
			if again, _ := m.signInNeededOnceSaved(id); !needed || since.IsZero() || !again.Equal(since) {
				t.Errorf("%v, then %v, needed %t", since, again, needed)
			}
			if file.saves != test.saves {
				t.Fatalf("saved %d times, want %d", file.saves, test.saves)
			}
			if test.saves == 0 {
				return
			}
			if _, noted := file.saved.Metadata[givenUpKey]; !noted {
				t.Error("no note in the file")
			}
			delete(file.saved.Metadata, givenUpKey)
			byHand["disabled"], _ = ParseCredentialBool(byHand["disabled"])
			if !reflect.DeepEqual(file.saved.Metadata, byHand) {
				t.Errorf("the file has %v, by hand it was %v", file.saved.Metadata, byHand)
			}
		})
	}
}

func TestADeletedFileIsNotWrittenAgain(t *testing.T) {
	file := madeUpLogin("claude", nil)
	path := file.onDisk(t, func(map[string]any) {})
	m, id := file.loaded(t), file.saved.ID
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m.change(t, id, refusedForGood)
	if _, needed := m.signInNeededOnceSaved(id); !needed || file.saves != 0 {
		t.Errorf("needed %t, saved %d times", needed, file.saves)
	}
}

func TestAHoldIsNotedOnceItsFileHasTheHold(t *testing.T) {
	file := madeUpLogin("claude", nil)
	path := file.onDisk(t, func(map[string]any) {})
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, heldByAnthropic)
	_, since, held := m.heldOnceSaved(id)
	if !held || file.saves != 0 {
		t.Fatalf("held %t, saved %d times over a file that doesn't have the hold", held, file.saves)
	}
	onHold, _ := m.GetByID(id)
	onHold.Metadata["disabled"] = true
	writeLogin(t, path, onHold.Metadata)
	if _, again, _ := m.heldOnceSaved(id); !again.Equal(since) || file.saves != 1 || !file.saved.Disabled {
		t.Errorf("since %v, then %v, saved %d times", since, again, file.saves)
	}
}

func TestANoteThatCouldNotBeTakenOutIsTakenOutLater(t *testing.T) {
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	m.signInNeededOnceSaved(id)
	m = file.loaded(t)
	m.change(t, id, func(auth *Auth) { auth.Metadata["refresh_token"] = "a-new-refresh-token" })
	file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
	if since, needed := m.signInNeededOnceSaved(id); needed {
		t.Fatalf("signed in again, needed since %v", since)
	}
	file.refuse = nil
	m.signInNeededOnceSaved(id)
	if note, stays := file.saved.Metadata[givenUpKey]; stays {
		t.Errorf("still in the file: %v", note)
	}
}

func TestANoteOutlivesAnUpdateThatDidNotKnowIt(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	beforeTheNote, _ := m.GetByID(id)
	m.change(t, id, func(auth *Auth) { m.givenUp = map[string]givenUpNote{id: {signInNeeded, longAgo, grantInUse(auth)}} })
	m.signInNeededOnceSaved(id)
	if _, err := m.Update(context.Background(), beforeTheNote); err != nil {
		t.Fatal(err)
	}
	m.change(t, id, refusedForGood)
	if since, needed := m.signInNeededOnceSaved(id); !needed || !since.Equal(longAgo) {
		t.Errorf("%v %t", since, needed)
	}
	if _, noted := file.saved.Metadata[givenUpKey]; !noted {
		t.Error("the update took the note out of the file for good")
	}
}

func TestASaveThatHasToMakeWayWritesNothingAndGoesAgain(t *testing.T) {
	file := madeUpLogin("claude", nil)
	file.onDisk(t, func(map[string]any) {})
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	read, reads := readAuthSnapshotFileFunc, 0
	defer func() { readAuthSnapshotFileFunc = read }()
	readAuthSnapshotFileFunc = func(path string) ([]byte, error) {
		if reads++; reads < 3 {
			m.metadataPersistPreempt(id).cancel()
		}
		if file.saves != 0 {
			t.Error("saved before it made way")
		}
		return read(path)
	}
	if _, needed := m.signInNeededOnceSaved(id); !needed || reads != 3 || file.saves != 1 {
		t.Errorf("needed %t, tried %d times, saved %d times", needed, reads, file.saves)
	}
}

func TestAskingAboutALoginNeverWaitsForItsFile(t *testing.T) {
	for name, held := range map[string]bool{"signed out": false, "on hold": true} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			if held {
				m.change(t, id, heldByAnthropic)
			}
			saving, goOn := make(chan struct{}, 8), make(chan struct{})
			file.refuse = func(context.Context) error { saving <- struct{}{}; <-goOn; return nil }
			answered := make(chan bool, 1)
			go func() {
				_, isSignedOut := m.LoginNeedsSignInSince(id)
				_, _, isHeld := m.LoginHeldByProvider(id)
				answered <- isSignedOut != held && isHeld == held
			}()
			<-saving
			select {
			case isRight := <-answered:
				if !isRight {
					t.Error("the wrong answer")
				}
			case <-time.After(10 * time.Second):
				t.Error("no answer while the login's file is being written")
			}
			close(goOn)
			m.waitUntilNoOneSaves(id)
			if note := savedNote(file.saved); note.since.IsZero() {
				t.Error("answered, but never saved")
			}
		})
	}
}

func TestASaveThatAlwaysHasToMakeWayWaitsForTheNextQuestion(t *testing.T) {
	file := madeUpLogin("claude", nil)
	file.onDisk(t, func(map[string]any) {})
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	read, reads, isBusy := readAuthSnapshotFileFunc, 0, true
	defer func() { readAuthSnapshotFileFunc = read }()
	readAuthSnapshotFileFunc = func(path string) ([]byte, error) {
		if reads++; isBusy {
			m.metadataPersistPreempt(id).cancel()
		}
		return read(path)
	}
	since, needed := m.signInNeededOnceSaved(id)
	if !needed || reads != 1+savesAgainAfterMakingWay || file.saves != 0 {
		t.Errorf("needed %t, tried %d times, saved %d times", needed, reads, file.saves)
	}
	isBusy = false
	if again, _ := m.signInNeededOnceSaved(id); !again.Equal(since) || file.saves != 1 {
		t.Errorf("since %v, then %v, saved %d times", since, again, file.saves)
	}
}

func TestEachQuestionGetsAllItsTries(t *testing.T) {
	const allTries = 1 + savesAgainAfterMakingWay
	for name, test := range map[string]struct {
		askedDuringTry int
		isFirstSaved   bool
	}{
		"asked while the note before it is saved":       {allTries, true},
		"asked while the note before it is given up on": {allTries, false},
		"asked while the note before it still goes on":  {allTries - 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", nil)
			file.onDisk(t, func(map[string]any) {})
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			read, reads := readAuthSnapshotFileFunc, 0
			defer func() { readAuthSnapshotFileFunc = read }()
			readAuthSnapshotFileFunc = func(path string) ([]byte, error) {
				reads++
				before, err := read(path)
				if reads == test.askedDuringTry {
					m.change(t, id, heldByAnthropic)
					onHold, _ := m.GetByID(id)
					onHold.Metadata["disabled"] = true
					writeLogin(t, path, onHold.Metadata)
					m.LoginHeldByProvider(id)
				}
				if goesThrough := reads == test.askedDuringTry+allTries || reads == test.askedDuringTry && test.isFirstSaved; !goesThrough {
					m.metadataPersistPreempt(id).cancel()
				}
				return before, err
			}
			m.signInNeededOnceSaved(id)
			if note := savedNote(file.saved); reads != test.askedDuringTry+allTries || note.reason != accountOnHold {
				t.Errorf("tried %d times, saved %+v", reads, note)
			}
		})
	}
}

func TestASaveKnowsTheTimeOfTheLastQuestion(t *testing.T) {
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	first := time.Now()
	theTokenEnds, later := first.Add(time.Minute), first.Add(2*time.Minute)
	m.change(t, id, heldByAnthropic)
	saving, goOn, saved := make(chan struct{}), make(chan struct{}), make(chan struct{})
	tries := 0
	file.refuse = func(context.Context) error {
		if tries++; tries == 1 {
			close(saving)
			<-goOn
		}
		return nil
	}
	go func() {
		defer close(saved)
		m.rememberGivingUp(context.Background(), id, first)
	}()
	<-saving
	m.change(t, id, func(auth *Auth) {
		auth.Disabled, auth.Status, auth.RequiresSignIn = false, StatusActive, true
		delete(auth.Metadata, antigravityTOSDisabledReasonKey)
		auth.Metadata["expired"] = theTokenEnds.Format(time.RFC3339)
	})
	if note := m.rememberGivingUp(context.Background(), id, later); note.reason != signInNeeded {
		t.Fatalf("once its token has ended: %+v", note)
	}
	m.metadataPersistPreempt(id).cancel()
	close(goOn)
	<-saved
	if note := savedNote(file.saved); note.reason != signInNeeded || !note.since.Equal(later.UTC().Truncate(time.Second)) {
		t.Errorf("saved %+v", note)
	}
}

func TestACodexSignInWithoutATokenIsNotTheLoginAroundIt(t *testing.T) {
	login := func(siwc map[string]any) *Auth {
		return &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "made-up-token", "refresh_token": "made-up-refresh-token", "use_siwc": true, "siwc": siwc}}
	}
	if grant := grantInUse(login(map[string]any{})); grant != "" {
		t.Errorf("no tokens, but a grant: %s", grant)
	}
	if grantInUse(login(map[string]any{"refresh_token": "one"})) == grantInUse(login(map[string]any{"refresh_token": "another"})) {
		t.Error("two sign-ins with one grant")
	}
}

func TestAResultNotesWhenTheGatewayGaveUp(t *testing.T) {
	file := madeUpLogin("claude", refusedForGood)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	saved := make(chan struct{}, 8)
	file.refuse = func(context.Context) error { saved <- struct{}{}; return nil }
	m.MarkResult(context.Background(), Result{AuthID: id, Provider: "claude", Model: budgetModel, Error: &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}})
	m.mu.RLock()
	note := m.givenUp[id]
	m.mu.RUnlock()
	if note.reason != signInNeeded || note.since.IsZero() {
		t.Errorf("%+v", note)
	}
	<-saved
}

func TestANoteThatCouldNotBeSavedIsSavedLater(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
	if _, needed := m.signInNeededOnceSaved(id); !needed {
		t.Fatal("the gateway gave up on it")
	}
	m.change(t, id, func(*Auth) {
		note := m.givenUp[id]
		note.since = longAgo
		m.givenUp[id] = note
	})
	if since, _ := m.signInNeededOnceSaved(id); !since.Equal(longAgo) {
		t.Errorf("since %v while it can't be saved", since)
	}
	file.refuse = nil
	m.signInNeededOnceSaved(id)
	if file.saves != 1 {
		t.Fatalf("saved %d times", file.saves)
	}
	if since, needed := file.loaded(t).signInNeededOnceSaved(id); !needed || !since.Equal(longAgo) {
		t.Errorf("after a restart: %v %t", since, needed)
	}
}

func TestAHoldDoesNotTakeOverTheTimeOfASignIn(t *testing.T) {
	longAgo := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	m.signInNeededOnceSaved(id)
	file.noteIsFrom(t, longAgo)
	m = file.loaded(t)
	m.change(t, id, heldByAnthropic)
	file.refuse = func(context.Context) error { return errors.New("no room on the disk") }
	if why, since, held := m.heldOnceSaved(id); !held || since.IsZero() || since.Equal(longAgo) {
		t.Errorf("%s since %v, held %t", why, since, held)
	}
}

func TestANoteEndsWithTheLoginItIsAbout(t *testing.T) {
	nested := func(token string) func(*Auth) {
		return func(auth *Auth) {
			delete(auth.Metadata, "access_token")
			delete(auth.Metadata, "refresh_token")
			auth.Metadata["token"] = map[string]any{"access_token": token, "refresh_token": token + "-refresh"}
		}
	}
	for name, test := range map[string]struct {
		login  func(*Auth)
		now    func(*Auth)
		needed bool
	}{
		"nested tokens":                       {nested("made-up"), func(*Auth) {}, true},
		"nested tokens after a new sign-in":   {nested("made-up"), nested("new"), false},
		"an API key in the same file":         {nil, func(auth *Auth) { auth.Attributes[AttributeAuthKind] = AuthKindAPIKey }, false},
		"a file with no tokens after restart": {func(auth *Auth) { delete(auth.Metadata, "access_token"); delete(auth.Metadata, "refresh_token") }, func(*Auth) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("antigravity", test.login)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			if _, needed := m.signInNeededOnceSaved(id); !needed {
				t.Fatal("the gateway gave up on it")
			}
			test.now(file.saved)
			if since, needed := file.loaded(t).signInNeededOnceSaved(id); needed != test.needed {
				t.Errorf("%v %t", since, needed)
			}
			if _, stays := file.saved.Metadata[givenUpKey]; stays != test.needed {
				t.Errorf("in the login's file: %t", stays)
			}
		})
	}
}

func TestSavingANoteMakesWayForAnUpdate(t *testing.T) {
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	auth, _ := m.GetByID(id)
	m.change(t, id, refusedForGood)
	saving, asked := make(chan struct{}), make(chan struct{})
	first := true
	file.refuse = func(ctx context.Context) error {
		if !first {
			return nil
		}
		first = false
		close(saving)
		<-ctx.Done()
		return ctx.Err()
	}
	go func() {
		defer close(asked)
		m.signInNeededOnceSaved(id)
	}()
	<-saving
	updated := make(chan error, 1)
	go func() {
		_, err := m.Update(context.Background(), auth)
		updated <- err
	}()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the update waits for the note")
	}
	<-asked
}

func TestANoteWaitsForTokensThatAreNotInTheFileYet(t *testing.T) {
	inBoth := func(auth *Auth) {
		auth.Metadata["use_siwc"], auth.Metadata["siwc"] = true, map[string]any{"access_token": "made-up-inner", "refresh_token": "made-up-inner-refresh"}
	}
	rotation := func(auth *Auth) {
		before := CloneMetadata(auth.Metadata)
		auth.Metadata["access_token"], auth.Metadata["refresh_token"] = "rotated", "rotated-refresh"
		auth.CodexRefreshPatch = codex.NewCredentialRefreshPatch(before, auth.Metadata, true, false)
	}
	for name, test := range map[string]struct {
		hasPath bool
		change  func(*Auth)
		saves   int
	}{
		"nothing rotated":                          {true, func(*Auth) {}, 1},
		"a rotation to save":                       {true, rotation, 0},
		"a rotation nobody will save":              {true, func(auth *Auth) { rotation(auth); auth.CodexRefreshPatch = nil }, 0},
		"a rotation to save where no path is told": {false, rotation, 0},
		"a saved rotation where no path is told": {false, func(auth *Auth) {
			rotation(auth)
			auth.CodexRefreshPatch.RecordPersistence(auth.Metadata)
		}, 1},
		"a login that was never saved": {false, func(auth *Auth) { auth.Storage = &codex.CodexTokenStorage{} }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("codex", inBoth)
			if test.hasPath {
				file.onDisk(t, func(map[string]any) {})
			}
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			m.change(t, id, test.change)
			if _, needed := m.signInNeededOnceSaved(id); !needed || file.saves != test.saves {
				t.Fatalf("needed %t, saved %d times, want %d", needed, file.saves, test.saves)
			}
			if test.saves > 0 && (file.saved.CodexRefreshPatch != nil || !hasSavedNote(file.saved)) {
				t.Errorf("saved with a rotation, or without the note: %v", file.saved.Metadata)
			}
		})
	}
}

func TestALoginSwitchedBackOnByHandIsNotNotedAsHeld(t *testing.T) {
	leftover := func(file map[string]any) { file[antigravityTOSDisabledReasonKey] = "TOS_VIOLATION" }
	file := madeUpLogin("antigravity", nil)
	file.onDisk(t, leftover)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, againstGooglesTerms)
	if why, _, _ := m.heldOnceSaved(id); why != "terms" || file.saves != 0 {
		t.Errorf("held for %q, saved %d times over a file that is switched on", why, file.saves)
	}

	file = madeUpLogin("antigravity", nil)
	file.onDisk(t, leftover)
	m = file.loaded(t)
	m.change(t, id, func(auth *Auth) {
		signedOut(auth)
		auth.Status = StatusError
		auth.Metadata[antigravityTOSDisabledReasonKey] = "TOS_VIOLATION"
	})
	if _, needed := m.signInNeededOnceSaved(id); !needed || file.saves != 1 {
		t.Errorf("needed %t, saved %d times", needed, file.saves)
	}
	if why, _, held := m.heldOnceSaved(id); held {
		t.Errorf("switched on, and held for %q", why)
	}
}

func TestOneSaveAtATimeForALogin(t *testing.T) {
	file := madeUpLogin("claude", nil)
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, refusedForGood)
	saving, goOn, saved := make(chan struct{}), make(chan struct{}), make(chan struct{})
	tries := 0
	file.refuse = func(context.Context) error {
		tries++
		if tries == 1 {
			close(saving)
			<-goOn
		}
		return errors.New("no room on the disk")
	}
	go func() {
		defer close(saved)
		m.signInNeededOnceSaved(id)
	}()
	<-saving
	for range 50 {
		if _, needed := m.LoginNeedsSignInSince(id); !needed {
			t.Error("not needed while it is being saved")
		}
	}
	m.change(t, id, heldByAnthropic)
	_, since, _ := m.LoginHeldByProvider(id)
	close(goOn)
	<-saved
	if tries != 2 {
		t.Errorf("tried %d times, want once for the sign-in and once for the hold", tries)
	}
	file.refuse = nil
	if _, again, held := m.heldOnceSaved(id); !held || !again.Equal(since) || file.saves != 1 {
		t.Errorf("since %v, then %v, saved %d times", since, again, file.saves)
	}
}

func TestARemovedLoginTakesItsNoteAlong(t *testing.T) {
	for name, remove := range map[string]func(*Manager, string) error{
		"removed":              func(m *Manager, id string) error { m.Remove(context.Background(), id); return nil },
		"gone when all reload": func(m *Manager, _ string) error { return m.Load(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			file := madeUpLogin("claude", nil)
			m, id := file.loaded(t), file.saved.ID
			m.change(t, id, refusedForGood)
			m.signInNeededOnceSaved(id)
			if err := remove(m, id); err != nil {
				t.Fatal(err)
			}
			if _, stays := m.givenUp[id]; stays {
				t.Error("the note stays")
			}
		})
	}
}

func TestAHoldSavedWhileItsNoteLooksForItIsNoted(t *testing.T) {
	file := madeUpLogin("claude", nil)
	file.onDisk(t, func(map[string]any) {})
	m, id := file.loaded(t), file.saved.ID
	m.change(t, id, heldByAnthropic)
	onHold, _ := m.GetByID(id)
	onHold.Metadata["disabled"] = true
	read, reads := readAuthSnapshotFileFunc, 0
	defer func() { readAuthSnapshotFileFunc = read }()
	readAuthSnapshotFileFunc = func(path string) ([]byte, error) {
		before, err := read(path)
		if reads++; reads == 1 {
			writeLogin(t, path, onHold.Metadata)
			m.LoginHeldByProvider(id)
		}
		return before, err
	}
	if _, _, held := m.heldOnceSaved(id); !held || reads != 2 || file.saves != 1 {
		t.Errorf("held %t, read %d times, saved %d times", held, reads, file.saves)
	}
}
