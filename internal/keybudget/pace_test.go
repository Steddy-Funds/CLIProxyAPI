package keybudget

import (
	"math"
	"slices"
	"testing"
	"time"
)

func near2(got, want, within float64) bool { return math.Abs(got-want) <= within }

func workedExample(t *testing.T) (*gateBench, time.Time, []gateLogin) {
	now := atUTC(t, "2026-12-25T04:58:00Z")
	bench := newGateBench(
		gateKey("prod", "free", "claude", 30.0, 150.0), gateKey("me", "free", "claude", 20.0, 100.0),
		gateKey("swarm", "limited"), gateKey("visitor", "free"),
	)
	logins := []gateLogin{
		{id: "far", provider: "claude", used: 63, resets: atUTC(t, "2026-12-31T15:00:00Z"), rate: 15},
		{id: "second", provider: "claude", used: 57, resets: atUTC(t, "2026-12-31T13:00:00Z"), rate: 15},
		{id: "third", provider: "claude", used: 56, resets: atUTC(t, "2026-12-31T13:00:00Z"), rate: 15},
		{id: "empty", provider: "claude", used: 100, resets: atUTC(t, "2026-12-25T09:00:00Z"), rate: 15},
		{id: "almost", provider: "claude", used: 99, resets: atUTC(t, "2026-12-29T08:00:00Z"), rate: 15},
	}
	bench.read(now, logins...)
	return bench, now, logins
}

func (b *gateBench) heldOn(id string, now time.Time) float64 {
	for _, login := range b.gate.read("claude", now).logins {
		if login.authID == id {
			return login.week.heldAll()
		}
	}
	return math.NaN()
}

func TestTheWorkedExample(t *testing.T) {
	bench, now, logins := workedExample(t)
	for id, want := range map[string]float64{"far": 25, "second": 0, "third": 0, "empty": 0, "almost": 0} {
		if held := bench.heldOn(id, now); !near2(held, want, 0.001) {
			t.Errorf("%s holds %v%%, want %v%%", id, held, want)
		}
	}
	pot := bench.gate.Pot("claude", now)
	if !near2(pot.PaceUSDPerHour/15, 0.645, 0.01) || !near2(pot.USD, 115, 3) || pot.CapUSD != pot.USD {
		t.Errorf("pot: %+v", pot)
	}

	for _, at := range []struct {
		used float64
		held int
	}{{72.9, 0}, {73, 1}, {80, 1}} {
		logins[0].used = at.used
		bench.read(now, logins...)
		if withheld := bench.withheld("visitor", "claude", now); len(withheld) != at.held {
			t.Errorf("at %v%% used a key without a guarantee is kept off %v", at.used, withheld)
		}
	}

	logins[0].used = 63
	refilled := atUTC(t, "2026-12-25T09:01:00Z")
	logins[3].used, logins[3].resets = 0, atUTC(t, "2027-01-01T09:00:00Z")
	bench.read(refilled, logins...)
	if far, moved := bench.heldOn("far", refilled), bench.heldOn("empty", refilled); far != 0 || !near2(moved, 25, 0.001) {
		t.Errorf("after the refill the farthest login so far holds %v%% and the refilled one %v%%", far, moved)
	}
	if pace := bench.gate.Pot("claude", refilled).PaceUSDPerHour / 15; !near2(pace, 1.28, 0.03) {
		t.Errorf("pace after the refill: %v%% an hour", pace)
	}
}

func TestALoginThatIsReadBeforeItsResetIsFullAfterIt(t *testing.T) {
	bench, _, _ := workedExample(t)
	justAfter := atUTC(t, "2026-12-25T05:00:00Z").Add(40 * time.Minute)
	bench.read(justAfter.Add(-30*time.Minute), gateLogin{id: "far", provider: "claude", used: 100, resets: justAfter.Add(-time.Minute), rate: 15})
	login := bench.gate.read("claude", justAfter).logins[0]
	if login.week.left != 100 || !login.week.resetsAt.Equal(justAfter.Add(-time.Minute).Add(week)) {
		t.Errorf("read as %+v", login.week)
	}
}

func TestAFreeResetSpeedsThePaceAndTheHoldSitsElsewhere(t *testing.T) {
	bench, now, logins := workedExample(t)
	before := bench.gate.Pot("claude", now).PaceUSDPerHour
	logins[0].free = 1
	bench.read(now, logins...)
	if bench.heldOn("far", now) != 0 || bench.heldOn("second", now) <= 0 {
		t.Errorf("held: %v and %v", bench.heldOn("far", now), bench.heldOn("second", now))
	}
	if after := bench.gate.Pot("claude", now).PaceUSDPerHour; !near2(after-before, 100*15/hours(logins[0].resets.Sub(now)), 1) {
		t.Errorf("pace went from %v to %v", before, after)
	}
	for i := range logins {
		logins[i].free = 1
	}
	bench.read(now, logins...)
	if !near2(bench.heldOn("far", now), 25, 0.001) {
		t.Errorf("with a free reset on every login the last of them all holds %v", bench.heldOn("far", now))
	}
}

type drained struct {
	left  float64
	reset time.Time
}

func serveOneCall(bench *gateBench, key string, usd float64, logins []gateLogin, now time.Time) bool {
	view, denied := bench.gate.Admit(key, []string{"claude"}, now)
	defer view.End()
	if denied != nil {
		return false
	}
	chosen := -1
	for i, login := range logins {
		if _, held := view.Withheld[login.id]; !held && login.used < 100 && (chosen < 0 || login.resets.Before(logins[chosen].resets)) {
			chosen = i
		}
	}
	if chosen < 0 {
		return false
	}
	logins[chosen].used = min(100, logins[chosen].used+usd/logins[chosen].rate)
	bench.ledger.spend(key, "claude", usd, now)
	return true
}

func burnToTheResets(t *testing.T, start time.Time, logins []gateLogin, prodUSDPerDay float64) []drained {
	const callUSD, polls = 0.02, 5 * time.Minute
	bench := newGateBench(gateKey("prod", "free", "claude", 10.0, 0.0), gateKey("swarm", "limited"))
	bench.ledger.recent["swarm"] = callUSD
	last := start
	for _, login := range logins {
		if login.resets.After(last) {
			last = login.resets
		}
	}
	var ends []drained
	for now := start; now.Before(last); {
		step := time.Minute
		for i := range logins {
			if toReset := logins[i].resets.Sub(now); toReset > 0 && toReset <= time.Hour {
				step = 5 * time.Second
			}
			if toReset := logins[i].resets.Sub(now); toReset > 0 && toReset <= 2*time.Minute {
				step = time.Second
			}
		}
		if prodUSDPerDay > 0 && !serveOneCall(bench, "prod", prodUSDPerDay*step.Hours()/24, logins, now) {
			t.Fatalf("%v: prod found nothing left", now)
		}
		if step < time.Minute || now.Sub(start)%polls == 0 {
			bench.read(now, logins...)
		}
		for serveOneCall(bench, "swarm", callUSD, logins, now) {
			bench.gate.write("claude", now)
		}
		next := now.Add(step)
		for i := range logins {
			if !logins[i].resets.After(next) && logins[i].resets.After(now) {
				ends = append(ends, drained{100 - logins[i].used, logins[i].resets})
				logins[i].used, logins[i].resets = 0, logins[i].resets.Add(week)
				bench.read(next, logins...)
			}
		}
		now = next
	}
	return ends
}

func TestTheEvenPaceEndsAtZeroAtTheReset(t *testing.T) {
	beforeTheClocksGoBack := atUTC(t, "2026-10-28T04:00:00Z")
	in := func(d time.Duration) time.Time { return beforeTheClocksGoBack.Add(d) }
	oneLogin := []gateLogin{{id: "a", provider: "claude", used: 20, resets: in(week), rate: 1}}
	fourLogins := []gateLogin{
		{id: "a", provider: "claude", used: 20, resets: in(30 * time.Hour), rate: 1},
		{id: "b", provider: "claude", used: 70, resets: in(77 * time.Hour), rate: 1.4},
		{id: "c", provider: "claude", used: 0, resets: in(120 * time.Hour), rate: 0.8},
		{id: "d", provider: "claude", used: 50, resets: in(week), rate: 1},
	}
	for name, week := range map[string]struct {
		logins        []gateLogin
		prodUSDPerDay float64
		mayBeLeft     float64
	}{
		"one login":   {oneLogin, 10, 0.01},
		"four logins": {fourLogins, 10, 0.01},
		"one login, its guarantee kept to the end":     {oneLogin, 0, 0.5},
		"four logins, their guarantee kept to the end": {fourLogins, 0, 0.5},
	} {
		t.Run(name, func(t *testing.T) {
			ends := burnToTheResets(t, beforeTheClocksGoBack, slices.Clone(week.logins), week.prodUSDPerDay)
			if len(ends) == 0 {
				t.Fatal("no reset was reached")
			}
			for _, end := range ends {
				t.Logf("%s: %.4f%% is left", end.reset.Format(time.RFC3339), end.left)
				if end.left > week.mayBeLeft {
					t.Errorf("%s: %.4f%% is left at the reset", end.reset.Format(time.RFC3339), end.left)
				}
			}
		})
	}
}
