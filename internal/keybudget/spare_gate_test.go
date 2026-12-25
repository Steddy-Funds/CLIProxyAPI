package keybudget

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type wholeBench struct {
	*gateBench
	t       *testing.T
	control *Control
	events  *eventLog
}

func newWholeBench(t *testing.T) *wholeBench {
	w := &wholeBench{gateBench: newGateBench(
		gateKey("prod", "free", "claude", 10.0, 0.0), gateKey("swarm", "limited"), gateKey("long", "spare"), gateKey("manager", "control"),
	), t: t, events: &eventLog{}}
	w.block.AgentLimits = config.KeyBudgetAgentLimits{MaxHours: 12, ExtraUSDPerDay: 50, RedemptionsPerDay: 1}
	gate := w.gate
	w.control = NewControl(Neighbours{Store: newDiskStore(), Pots: gate, Feed: w.events}, ControlDeps{
		Levels: func() []LoginLevels {
			gate.mu.Lock()
			defer gate.mu.Unlock()
			return gate.levels
		},
		Enabled: gate.enabled, Enforcing: gate.Enforcing,
	})
	gate.SetControls(w.control)
	w.control.Apply(&w.block, gateNoon)
	return w
}

func (w *wholeBench) runs(from, until time.Time, logins ...gateLogin) {
	for now := from; !now.After(until); now = now.Add(time.Minute) {
		w.read(now, logins...)
		w.gate.Refresh(now)
		w.control.Tick(now)
	}
}

func (w *wholeBench) spare(now time.Time) *Spare {
	status := &Status{Providers: []ProviderStatus{{Provider: "claude"}}}
	w.control.Describe(status, now)
	return status.Providers[0].Spare
}

func (w *wholeBench) servesSpare(now time.Time) bool {
	view, reason := w.serves("long", "claude", now)
	view.End()
	return reason == "" && len(view.Withheld) < len(w.control.levels())
}

func out(id string, resets time.Time) gateLogin {
	login := halfUsed(id, "claude")
	login.used, login.resets = 100, resets
	return login
}

func TestSpareWaitsForALoginThoughAFreeResetFillsThePot(t *testing.T) {
	w := newWholeBench(t)
	itsReset := gateNoon.Add(20 * time.Hour)
	refillable, other := out("refillable", itsReset), out("other", itsReset.Add(48*time.Hour))
	refillable.free = 1
	for now := gateNoon; now.Before(itsReset); now = now.Add(time.Hour) {
		w.runs(now, now.Add(59*time.Minute), refillable, other)
		if status := w.spare(now); status.Open || status.Since != nil || w.servesSpare(now) {
			t.Fatalf("open at %v with no login to serve it: %+v", now, status)
		}
	}
	before := itsReset.Add(-8 * time.Hour)
	w.runs(before, before, refillable, other)
	pot := w.gate.Pot("claude", before)
	if pot.USD < 3*pot.PaceUSDPerHour || pot.Servable {
		t.Fatalf("the pot has to be full and out of reach: %+v", pot)
	}
	if status := w.spare(before); status.EarliestOpenAt == nil || !status.EarliestOpenAt.Equal(itsReset) {
		t.Errorf("earliest opening %v, want the login's reset %v", status.EarliestOpenAt, itsReset)
	}

	w.runs(itsReset, itsReset, refillable, other)
	if status := w.spare(itsReset); !status.Open || !status.Since.Equal(itsReset) || !w.servesSpare(itsReset) {
		t.Errorf("the login has reset and spare is closed: %+v, pot %+v", status, w.gate.Pot("claude", itsReset))
	}
}

func TestTheForecastExpectsNothingBeforeALoginServes(t *testing.T) {
	w := newWholeBench(t)
	itsReset := gateNoon.Add(20 * time.Hour)
	refillable := out("refillable", itsReset)
	refillable.free = 1
	now := gateNoon.Add(4 * time.Hour)
	w.runs(gateNoon, now, refillable)
	expected := func(hours int) (float64, *time.Time) {
		item := w.control.Forecast(hours, now).Providers[0]
		if item.SpareExpectedUSD == nil {
			t.Fatalf("nothing is known: %+v", item)
		}
		return *item.SpareExpectedUSD, item.SpareOpensAt
	}
	if usd, opens := expected(15); usd != 0 || opens != nil {
		t.Errorf("an hour before the reset: $%v from %v", usd, opens)
	}
	pot := w.gate.Pot("claude", now)
	if usd, opens := expected(20); opens == nil || !opens.Equal(itsReset) || usd <= 0 || usd > pot.CapUSD+4*pot.PaceUSDPerHour {
		t.Errorf("four hours after the reset: $%v from %v, pot %+v", usd, opens, pot)
	}
}

func TestSpareClosesOnceNoLoginHasServedForTenMinutes(t *testing.T) {
	for name, freeResets := range map[string]int{"a free reset keeps the pot full": 1, "nothing is left at all": 0} {
		t.Run(name, func(t *testing.T) {
			w := newWholeBench(t)
			login := halfUsed("a", "claude")
			opened := gateNoon.Add(3 * time.Hour)
			w.runs(gateNoon, opened, login)
			if !w.spare(opened).Open || !w.servesSpare(opened) {
				t.Fatalf("not open after three hours: %+v", w.spare(opened))
			}
			ranOut := opened.Add(time.Minute)
			login.used, login.free = 100, freeResets
			w.runs(ranOut, ranOut.Add(9*time.Minute), login)
			if w.servesSpare(ranOut.Add(9 * time.Minute)) {
				t.Error("a login that is used up serves")
			}
			if potIsStillFull := freeResets > 0; w.spare(ranOut.Add(9*time.Minute)).Open != potIsStillFull {
				t.Errorf("after nine minutes: %+v", w.spare(ranOut.Add(9*time.Minute)))
			}
			end := ranOut.Add(10 * time.Minute)
			w.runs(end, end, login)
			if status := w.spare(end); status.Open || *status.ClosedReason != ClosedUsed || status.USDNow == nil || *status.USDNow != 0 {
				t.Errorf("after ten minutes: %+v", status)
			}
		})
	}
}

func TestSpareStaysOpenWhenNoLoginServesForFiveMinutes(t *testing.T) {
	w := newWholeBench(t)
	login := halfUsed("a", "claude")
	opened := gateNoon.Add(3 * time.Hour)
	w.runs(gateNoon, opened, login)
	since := *w.spare(opened).Since
	for _, pause := range []time.Duration{0, 5 * time.Minute, 10 * time.Minute} {
		start := opened.Add(time.Minute + 2*pause)
		login.fiveUsed, login.fiveResets, login.fiveRate = 100, start.Add(5*time.Minute), 1
		w.runs(start, start.Add(4*time.Minute), login)
		if w.servesSpare(start) {
			t.Error("a login out for its five hours serves")
		}
		login.fiveUsed, login.fiveResets = 1, start.Add(5*time.Hour)
		w.runs(start.Add(5*time.Minute), start.Add(9*time.Minute), login)
		if status := w.spare(start.Add(9 * time.Minute)); !status.Open || !status.Since.Equal(since) {
			t.Fatalf("closed after a pause of five minutes: %+v", status)
		}
	}
	if !w.servesSpare(opened.Add(30 * time.Minute)) {
		t.Error("open and refused")
	}
}

func (w *wholeBench) switchTo(enforce string, now time.Time) {
	block := w.block
	block.Enforce = enforce
	w.control.Apply(&block, now)
	w.gate.SetConfig(&block)
}

func TestAPotThatIsFullBecauseTheLimitsWereOffIsNotSpare(t *testing.T) {
	for name, openBefore := range map[string]bool{"spare was open": true, "the limited keys had used it up": false} {
		t.Run(name, func(t *testing.T) {
			w := newWholeBench(t)
			login := halfUsed("a", "claude")
			off := gateNoon.Add(4 * time.Hour)
			w.runs(gateNoon, off, login)
			if !openBefore {
				w.setPot("claude", 0, off)
				w.control.Tick(off)
			}
			if w.spare(off).Open != openBefore {
				t.Fatalf("before: %+v", w.spare(off))
			}
			on := off.Add(5 * time.Minute)
			w.switchTo(config.KeyBudgetEnforceOff, off)
			w.runs(off, on, login)
			w.switchTo(w.block.Enforce, on)
			w.gate.Refresh(on)
			if pot := w.gate.Pot("claude", on); pot.USD != pot.CapUSD {
				t.Fatalf("the pot doesn't start anew: %+v", pot)
			}
			lastClosed := on.Add(3*time.Hour - time.Minute)
			w.runs(on, lastClosed, login)
			if status := w.spare(lastClosed); status.Open || w.servesSpare(lastClosed) || !status.EarliestOpenAt.Equal(on.Add(3*time.Hour)) {
				t.Errorf("open before three hours were counted: %+v", status)
			}
			w.runs(on.Add(3*time.Hour), on.Add(3*time.Hour), login)
			if !w.spare(on.Add(3 * time.Hour)).Open {
				t.Error("closed after three hours")
			}
		})
	}
}

func TestSpareIsRefusedFromTheMomentTheLimitsAreSwitchedOff(t *testing.T) {
	w := newWholeBench(t)
	login := halfUsed("a", "claude")
	now := gateNoon.Add(4 * time.Hour)
	w.runs(gateNoon, now, login)
	if !w.servesSpare(now) {
		t.Fatal("not open")
	}
	w.switchTo(config.KeyBudgetEnforceOff, now)
	w.switchTo(w.block.Enforce, now)
	w.gate.Refresh(now)
	if w.servesSpare(now) {
		t.Error("served from the new pot before the next tick")
	}
	w.control.Tick(now)
	if status := w.spare(now); status.Open || *status.ClosedReason != ClosedStale {
		t.Errorf("after the tick: %+v", status)
	}
}

func TestAStoreThatNeverAnswersKeepsSpareClosedAndTheLimitedKeyServed(t *testing.T) {
	w := newWholeBench(t)
	w.store.broken = errors.New("no answer")
	broken := newDiskStore()
	broken.failLoad, broken.failSave = errors.New("no answer"), errors.New("no answer")
	w.control.n.Store = broken
	last := gateNoon.Add(4 * time.Hour)
	for now := gateNoon; !now.After(last); now = now.Add(time.Hour) {
		w.runs(now, now, halfUsed("a", "claude"))
		if w.servesSpare(now) {
			t.Errorf("a spare key is served at %v", now)
		}
		view, reason := w.serves("swarm", "claude", now)
		view.End()
		if reason != "" {
			t.Errorf("the limited key is refused at %v: %s", now, reason)
		}
	}
}

func TestManyCallersStopAtTheKeepLineOfTheRealChanges(t *testing.T) {
	const callUSD, fit = 2.0, 5
	w := newWholeBench(t)
	w.ledger.recent["long"], w.ledger.recent["swarm"] = callUSD, callUSD
	login := halfUsed("a", "claude")
	opened := gateNoon.Add(3 * time.Hour)
	w.runs(gateNoon, opened, login)
	if !w.spare(opened).Open {
		t.Fatalf("not open: %+v", w.spare(opened))
	}
	keepUSD := 2 * w.gate.Pot("claude", opened).PaceUSDPerHour
	w.setPot("claude", keepUSD+fit*callUSD, opened)

	var mu sync.Mutex
	var served int
	var callers sync.WaitGroup
	start := make(chan struct{})
	for caller := range fiftyCallers {
		callers.Go(func() {
			<-start
			for range 20 {
				if view, denied := w.gate.Admit("long", []string{"claude"}, opened); denied == nil && view.Withheld["a"] == nil {
					mu.Lock()
					served++
					mu.Unlock()
				}
				switch caller % 4 {
				case 0:
					w.control.Tick(opened)
				case 1:
					w.gate.Refresh(opened)
				case 2:
					w.spare(opened)
				case 3:
					w.control.Forecast(9, opened)
				}
			}
		})
	}
	close(start)
	callers.Wait()
	if served != fit {
		t.Errorf("%d calls were served, and %d fit above the keep line", served, fit)
	}
	if left := w.gate.Pot("claude", opened).USD; !near2(left, keepUSD, 1e-6) {
		t.Errorf("$%v left, and $%v belong to the limited keys", left, keepUSD)
	}
	if status := w.spare(opened); status.Open || *status.ClosedReason != ClosedUsed {
		t.Errorf("status: %+v", status)
	}
	if view, reason := w.serves("swarm", "claude", opened); reason != "" {
		t.Errorf("the limited key is refused what was kept for it: %s", reason)
	} else {
		view.End()
	}
}

func TestAnExtraOpensAnEmptyPotAndEndsByItsDollars(t *testing.T) {
	t.Run("ledger read", func(t *testing.T) {
		w := newWholeBench(t)
		w.ledger.mergeEarlierUse("swarm", "claude", 25, gateNoon.Add(-time.Hour))
		w.spendsAnExtra(t)
	})
	t.Run("a store that never answers the gate and the ledger", func(t *testing.T) {
		w := newWholeBench(t)
		w.store.broken = errors.New("no answer")
		w.spendsAnExtra(t)
	})
}

func (w *wholeBench) spendsAnExtra(t *testing.T) {
	t.Helper()
	const callUSD, extraUSD = 2.0, 6.0
	w.ledger.recent["swarm"] = callUSD
	login := halfUsed("a", "claude")
	w.runs(gateNoon, gateNoon, login)
	w.setPot("claude", 0, gateNoon)
	if _, reason := w.serves("swarm", "claude", gateNoon); reason != "pace" {
		t.Fatalf("an empty pot refuses with %q", reason)
	}
	request := extra(extraUSD, 60)
	request.ID, request.Reason, request.Thread = "extra-1", "work that can't wait", "thread:budget"
	if _, refusal := w.control.Change(t.Context(), "manager", request, at(gateNoon)); refusal != nil {
		t.Fatal(refusal)
	}
	calls := 0
	for ; calls < 10; calls++ {
		view, reason := w.serves("swarm", "claude", gateNoon)
		if reason != "" {
			break
		}
		w.ledger.spend("swarm", "claude", callUSD, gateNoon)
		view.End()
		w.gate.Refresh(gateNoon)
		w.control.Tick(gateNoon)
	}
	if calls != extraUSD/callUSD {
		t.Errorf("%d calls of $%v ran on an extra of $%v", calls, callUSD, extraUSD)
	}
	if ends := w.events.reasons(EventChangeEnded); len(ends) != 1 || ends[0] != EndedDollars {
		t.Errorf("ended as %v", ends)
	}
}
