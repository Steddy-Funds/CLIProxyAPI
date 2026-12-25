package auth

import (
	"context"
	"testing"
	"time"
)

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
