package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var refilledForTest = time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)

func loginReadBeforeItsRefill(t *testing.T) (*Manager, *Auth) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	reading := QuotaState{ObservedAt: refilledForTest.Add(-time.Minute), Signals: map[string]string{"seven_day": "100"}}
	if _, err := manager.Register(context.Background(), &Auth{
		ID: "login", Provider: "claude", Status: StatusActive, Quota: reading,
		ModelStates: map[string]*ModelState{"some-model": {Status: StatusActive, Quota: reading}},
		Metadata:    map[string]any{"type": "claude", "access_token": "old-access", "refresh_token": "old-refresh"},
	}); err != nil {
		t.Fatal(err)
	}
	older, _ := manager.GetByID("login")
	return manager, older
}

func refill(t *testing.T, manager *Manager) {
	t.Helper()
	if _, _, err := manager.ResetQuota(context.Background(), "login"); err != nil {
		t.Fatal(err)
	}
	if !manager.ForgetQuotaReading("login", refilledForTest) {
		t.Fatal("nothing was forgotten")
	}
}

func wantNoOldReading(t *testing.T, manager *Manager, accessToken string) {
	t.Helper()
	now, _ := manager.GetByID("login")
	if len(now.Quota.Signals) != 0 {
		t.Errorf("the login's old reading is back: %+v", now.Quota)
	}
	for model, state := range now.ModelStates {
		if len(state.Quota.Signals) != 0 {
			t.Errorf("the old reading of %s is back: %+v", model, state.Quota)
		}
	}
	if got := authAccessToken(now); got != accessToken {
		t.Errorf("the access token is %q, want %q", got, accessToken)
	}
}

type heldUpRefresh struct {
	countingRefreshExecutor
	started, release chan struct{}
}

func (e *heldUpRefresh) Refresh(_ context.Context, login *Auth) (*Auth, error) {
	close(e.started)
	<-e.release
	refreshed := login.Clone()
	refreshed.Metadata["access_token"], refreshed.Metadata["refresh_token"] = "new-access", "new-refresh"
	return refreshed, nil
}

func TestATokenRefreshFromBeforeTheRefillBringsNoOldReadingBack(t *testing.T) {
	manager, _ := loginReadBeforeItsRefill(t)
	executor := &heldUpRefresh{countingRefreshExecutor{id: "claude"}, make(chan struct{}), make(chan struct{})}
	manager.RegisterExecutor(executor)
	done := make(chan error, 1)
	go func() {
		_, err := manager.refreshAuthForRequest(WithForceRefresh(context.Background()), "login", "")
		done <- err
	}()
	<-executor.started
	refill(t, manager)
	close(executor.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantNoOldReading(t, manager, "new-access")
}

func TestAReloadedLoginFileBringsNoOldReadingBack(t *testing.T) {
	for name, changed := range map[string]string{"the same tokens": "old-access", "new tokens": "new-access"} {
		t.Run(name, func(t *testing.T) {
			manager, older := loginReadBeforeItsRefill(t)
			refill(t, manager)
			path := filepath.Join(t.TempDir(), "login.json")
			data := []byte(`{"type":"claude","access_token":"` + changed + `"}`)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			reloaded := older.Clone()
			reloaded.Generation, reloaded.RegistrationEpoch = 0, 0
			reloaded.Metadata["access_token"] = changed
			reloaded.BindFileSnapshot(path, data)
			if !reloaded.HasFileSnapshot() {
				t.Fatal("it isn't a file's snapshot")
			}
			if _, err := manager.Update(context.Background(), reloaded); err != nil {
				t.Fatal(err)
			}
			wantNoOldReading(t, manager, changed)
		})
	}
}

func TestAForgottenQuotaReadingStaysForgotten(t *testing.T) {
	refilled := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)
	reading := func(at time.Time) QuotaState {
		return QuotaState{ObservedAt: at, Signals: map[string]string{"seven_day": "100"}}
	}
	manager := NewManager(nil, nil, nil)
	login := &Auth{ID: "login", Provider: "claude", Quota: reading(refilled.Add(-time.Minute)), ModelStates: map[string]*ModelState{
		"before": {Quota: reading(refilled.Add(-time.Second))},
		"after":  {Quota: reading(refilled.Add(time.Second))},
	}}
	if _, err := manager.Register(context.Background(), login); err != nil {
		t.Fatal(err)
	}
	older, _ := manager.GetByID("login")
	if !manager.ForgetQuotaReading("login", refilled) {
		t.Fatal("nothing was forgotten")
	}
	check := func(when string) {
		t.Helper()
		now, _ := manager.GetByID("login")
		if len(now.Quota.Signals) != 0 || len(now.ModelStates["before"].Quota.Signals) != 0 {
			t.Errorf("%s: an old reading is there: %+v", when, now.Quota)
		}
		if len(now.ModelStates["after"].Quota.Signals) == 0 {
			t.Errorf("%s: a reading from after the refill is gone", when)
		}
	}
	check("at once")
	now, _ := manager.GetByID("login")
	if merged := mergeQuotaObservation(now.Quota, older.Quota); len(merged.Signals) != 0 {
		t.Errorf("an older copy wins a merge: %+v", merged)
	}
	if _, err := manager.Update(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	check("after an Update with an older copy")
	if manager.ForgetQuotaReading("login", refilled) {
		t.Error("it was forgotten twice")
	}
	if manager.ForgetQuotaReading("nobody", refilled) || manager.ForgetQuotaReading("login", time.Time{}) {
		t.Error("a login that isn't there, or no time, forgot something")
	}
}
