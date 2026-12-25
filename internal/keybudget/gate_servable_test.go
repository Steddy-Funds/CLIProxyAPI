package keybudget

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestThePotSaysWhetherAnyLoginCanServe(t *testing.T) {
	login := func(id string, change func(*gateLogin)) gateLogin {
		l := halfUsed(id, "claude")
		change(&l)
		return l
	}
	itsReset := halfUsed("any", "claude").resets
	untouched := func(*gateLogin) {}
	usedUp := func(l *gateLogin) { l.used = 100 }
	atItsHold := func(l *gateLogin) { l.used = 95 }
	usedUpWithAFreeReset := func(l *gateLogin) { l.used, l.free = 100, 1 }
	outByItsFiveHours := func(l *gateLogin) { l.fiveUsed, l.fiveResets = 100, gateNoon.Add(2*time.Hour) }
	for name, test := range map[string]struct {
		logins   []gateLogin
		disabled []string
		at       time.Time
		known    bool
		servable bool
		opens    time.Time
	}{
		"one login with room":                               {logins: []gateLogin{login("a", untouched)}, known: true, servable: true},
		"every login out or held, a free reset nobody uses": {logins: []gateLogin{login("a", atItsHold), login("b", usedUpWithAFreeReset)}, known: true, opens: itsReset},
		"one login held and one free":                       {logins: []gateLogin{login("a", atItsHold), login("b", func(l *gateLogin) { l.free = 1 })}, known: true, servable: true},
		"out by its five hours only":                        {logins: []gateLogin{login("a", outByItsFiveHours)}, known: true, opens: gateNoon.Add(2 * time.Hour)},
		"the five hours start again":                        {logins: []gateLogin{login("a", func(l *gateLogin) { l.fiveUsed, l.fiveResets = 100, gateNoon.Add(time.Minute) })}, at: gateNoon.Add(2 * time.Minute), known: true, servable: true},
		"the login with room is switched off":               {logins: []gateLogin{login("a", untouched), login("b", usedUp)}, disabled: []string{"a"}, known: true, opens: itsReset},
		"all switched off":                                  {logins: []gateLogin{login("a", untouched)}, disabled: []string{"a"}},
		"stale levels":                                      {logins: []gateLogin{login("a", untouched)}, at: gateNoon.Add(levelLife + time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			bench := newGateBench(gateKey("prod", "free", "claude", 20.0, 0.0), gateKey("swarm", "limited"), gateKey("long", "spare"))
			bench.read(gateNoon, test.logins...)
			for _, id := range test.disabled {
				bench.disable(id, true)
			}
			now := gateNoon
			if !test.at.IsZero() {
				now = test.at
			}
			pot := bench.gate.Pot("claude", now)
			if pot.Known != test.known || pot.Servable != test.servable {
				t.Errorf("known %v, servable %v: %+v", pot.Known, pot.Servable, pot)
			}
			if !pot.ServableAt.Equal(test.opens) {
				t.Errorf("servable at %v, want %v", pot.ServableAt, test.opens)
			}
		})
	}
}

func TestAFullPotWithNoLoginToServeItIsNotServable(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 20.0, 0.0), gateKey("long", "spare"))
	bench.controls.spare = func(string, time.Time) bool { return true }
	held, refillable := halfUsed("held", "claude"), halfUsed("refillable", "claude")
	held.used, refillable.used, refillable.free = 95, 100, 1
	bench.read(gateNoon, held, refillable)
	pot := bench.gate.Pot("claude", gateNoon)
	if pot.USD <= 0 || pot.PaceUSDPerHour <= 0 || pot.Servable {
		t.Errorf("the free reset counts for the pace, yet nothing can serve: %+v", pot)
	}
	view, reason := bench.serves("long", "claude", gateNoon)
	view.End()
	if reason == "" && (view.Withheld["held"] == nil || view.Withheld["held"].Reason != auth.BudgetReasonHold) {
		t.Errorf("the held login serves a spare key: %+v", view)
	}
	refillable.used, refillable.free = 0, 0
	bench.read(gateNoon.Add(time.Minute), held, refillable)
	if !bench.gate.Pot("claude", gateNoon.Add(time.Minute)).Servable {
		t.Error("the reset is redeemed and the login can serve")
	}
}

func TestTheForecastSkipsAResetThatLeavesTheLoginHeld(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 100.0, 0.0), gateKey("long", "spare"))
	first, second := halfUsed("first", "claude"), halfUsed("second", "claude")
	first.used, second.used = 100, 100
	first.resets, second.resets = gateNoon.Add(24*time.Hour), gateNoon.Add(48*time.Hour)
	bench.read(gateNoon, first, second)
	if pot := bench.gate.Pot("claude", gateNoon); pot.Servable || !pot.ServableAt.Equal(second.resets) {
		t.Errorf("servable %v, at %v: the first login goes whole to the guarantee, so want %v", pot.Servable, pot.ServableAt, second.resets)
	}
	bench.read(first.resets, first, second)
	if held := bench.withheld("long", "claude", first.resets); bench.gate.Pot("claude", first.resets).Servable {
		t.Errorf("after the first reset nothing is open yet: withheld %v", held)
	}
	bench.read(second.resets, first, second)
	if !bench.gate.Pot("claude", second.resets).Servable {
		t.Error("after the second reset a login is open")
	}
}
