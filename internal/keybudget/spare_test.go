package keybudget

import (
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type tank struct {
	mu       sync.Mutex
	state    PotState
	reserved float64
	panics   bool
}

func (p *tank) Pot(string, time.Time) PotState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.panics {
		panic("pot")
	}
	state := p.state
	state.USD -= p.reserved
	return state
}

type spareBench struct {
	t         *testing.T
	store     *diskStore
	pot       *tank
	levels    []LoginLevels
	disabled  bool
	enforcing bool
	c         *Control
}

const (
	pace = 20.0
	open = 3 * pace
	keep = 2 * pace
)

func newSpareBench(t *testing.T) *spareBench {
	b := &spareBench{
		t: t, store: newDiskStore(), enforcing: true,
		pot: &tank{state: PotState{Known: true, Servable: true, CapUSD: 12 * pace, PaceUSDPerHour: pace}},
	}
	b.start(noon.Add(-4 * time.Hour))
	b.c.Tick(noon)
	return b
}

func (b *spareBench) loseLedgerAndSpells() { b.store = newDiskStore() }

func (b *spareBench) start(now time.Time) {
	b.c = NewControl(Neighbours{Store: b.store, Pots: b.pot}, ControlDeps{
		Levels:    func() []LoginLevels { return b.levels },
		Enabled:   func(string) bool { return !b.disabled },
		Enforcing: func(string, time.Time) bool { return b.enforcing },
	})
	b.c.Apply(budgetBlock(), now)
	b.tick(now)
}

func (b *spareBench) tick(now time.Time) {
	b.levels = []LoginLevels{{AuthID: "a", Index: "1", Provider: "claude", Masked: "a…@example.com", ReadAt: now}}
	b.c.Tick(now)
}

func (b *spareBench) fill(usd float64, now time.Time) {
	b.pot.mu.Lock()
	b.pot.state.USD = usd
	b.pot.mu.Unlock()
	b.tick(now)
}

func (b *spareBench) status(now time.Time) *Spare {
	status := &Status{Providers: []ProviderStatus{{Provider: "claude"}}}
	b.c.Describe(status, now)
	return status.Providers[0].Spare
}

func TestSpareOpensAtThreeHoursAndClosesAtTwo(t *testing.T) {
	b := newSpareBench(t)
	at := noon
	for _, step := range []struct {
		usd  float64
		want bool
	}{{0, false}, {keep + 1, false}, {open - 0.01, false}, {open, true}, {keep + 0.01, true}, {keep, false}, {open - 0.01, false}, {open + 1, true}, {-5, false}} {
		at = at.Add(time.Minute)
		b.fill(step.usd, at)
		if got := b.c.Spare("claude", at); got != step.want {
			t.Errorf("at $%v: %v", step.usd, got)
		}
	}
	if b.c.Spare("codex", at) {
		t.Error("open on a provider nobody knows")
	}
}

func TestTheCallThatFindsTheKeepLineClosesSpare(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.pot.state.USD = keep
	if b.c.Spare("claude", noon.Add(time.Second)) {
		t.Error("served at the keep line, before any tick")
	}
	b.pot.state.USD = open - 1
	if b.c.Spare("claude", noon.Add(2*time.Second)) {
		t.Error("a reservation that was given back opened it again below three hours")
	}
	b.tick(noon.Add(3 * time.Second))
	if status := b.status(noon.Add(3 * time.Second)); status.Open || *status.ClosedReason != ClosedUsed || !status.LastClosedAt.Equal(noon.Add(time.Second)) {
		t.Errorf("status: %+v", status)
	}
}

func TestSpareIsClosedOnAnyDoubt(t *testing.T) {
	for name, spoil := range map[string]func(*spareBench){
		"pot unknown":       func(b *spareBench) { b.pot.state.Known = false },
		"a pace below zero": func(b *spareBench) { b.pot.state.PaceUSDPerHour = -1 },
		"not a number":      func(b *spareBench) { b.pot.state.USD = math.NaN() },
		"endless":           func(b *spareBench) { b.pot.state.USD = math.Inf(1) },
		"pot panics":        func(b *spareBench) { b.pot.panics = true },
		"levels old":        func(b *spareBench) { b.levels[0].ReadAt = noon.Add(-time.Hour) },
		"levels ahead":      func(b *spareBench) { b.levels[0].ReadAt = noon.Add(time.Hour) },
		"no levels":         func(b *spareBench) { b.levels = nil },
		"another provider":  func(b *spareBench) { b.levels[0].Provider = "codex" },
		"every login off":   func(b *spareBench) { b.disabled = true },
		"not enforcing yet": func(b *spareBench) { b.enforcing = false },
		"no block":          func(b *spareBench) { b.c.Apply(nil, noon) },
		"nobody to ask":     func(b *spareBench) { b.c.deps = ControlDeps{} },
	} {
		t.Run(name, func(t *testing.T) {
			b := newSpareBench(t)
			b.fill(open+100, noon)
			if !b.c.Spare("claude", noon) {
				t.Fatal("not open to begin with")
			}
			spoil(b)
			if b.c.Spare("claude", noon) {
				t.Error("served")
			}
			b.c.Tick(noon.Add(time.Minute))
			b.c.Tick(noon.Add(12 * time.Minute))
			if b.c.Spare("claude", noon.Add(12*time.Minute)) || b.c.spare.at["claude"].Open || b.c.spare.at["claude"].ClosedReason != ClosedStale {
				t.Errorf("after the grace: %+v", b.c.spare.at["claude"])
			}
		})
	}
}

func TestALoginLessPotIsUsedUpAndExpectsNothing(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.pot.state = PotState{Known: true, ServableAt: noon.Add(48 * time.Hour), LimitedUSDLastHour: 1}
	if b.c.Spare("claude", noon) {
		t.Error("open with nothing left")
	}
	b.tick(noon)
	status := b.status(noon)
	if status.Open || *status.ClosedReason != ClosedUsed || *status.USDNow != 0 || *status.USDExpected != 0 || status.EarliestOpenAt != nil {
		t.Errorf("status: %+v", status)
	}
	if item := b.c.Forecast(100, noon).Providers[0]; *item.SpareExpectedUSD != 0 || item.SpareOpensAt != nil {
		t.Errorf("forecast: %+v", item)
	}
}

func TestDollarsWithoutAPaceAreNotSpare(t *testing.T) {
	b := newSpareBench(t)
	b.pot.state = PotState{Known: true, Servable: true, USD: open}
	b.tick(noon)
	if status := b.status(noon); status.Open || status.EarliestOpenAt != nil || *status.USDExpected != 0 {
		t.Errorf("opened: %+v", status)
	}

	b = newSpareBench(t)
	b.fill(open, noon)
	b.pot.state.PaceUSDPerHour = 0
	if b.c.Spare("claude", noon) {
		t.Error("a call is served")
	}
	b = newSpareBench(t)
	b.fill(open, noon)
	b.pot.state.PaceUSDPerHour = 0
	b.tick(noon.Add(time.Second))
	if status := b.status(noon.Add(time.Second)); status.Open {
		t.Errorf("stays open with no caller: %+v", status)
	}
}

func TestSpareThatNeverOpensExpectsNothing(t *testing.T) {
	for name, pot := range map[string]PotState{
		"no login ever serves":               {Known: true, USD: open, CapUSD: 12 * pace, PaceUSDPerHour: pace},
		"the pot never holds enough to open": {Known: true, Servable: true, USD: keep, CapUSD: open - 1, PaceUSDPerHour: pace},
	} {
		b := newSpareBench(t)
		b.pot.state = pot
		b.tick(noon)
		if status := b.status(noon); status.Open || *status.USDExpected != 0 || status.EarliestOpenAt != nil {
			t.Errorf("%s: %+v", name, status)
		}
		if item := b.c.Forecast(48, noon).Providers[0]; *item.SpareNowUSD != 0 || *item.SpareExpectedUSD != 0 || item.SpareOpensAt != nil {
			t.Errorf("%s: expects $%v at %v", name, *item.SpareExpectedUSD, item.SpareOpensAt)
		}
	}
}

func TestSpareIsClosedWithoutAStoreOrNeighbours(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.store.failLoad = errors.New("unreadable")
	b.start(noon)
	if b.c.Spare("claude", noon) || b.status(noon) != nil {
		t.Error("open on a store that can't be read")
	}
	alone := NewControl(Neighbours{}, ControlDeps{})
	alone.Apply(budgetBlock(), noon)
	alone.Tick(noon)
	if alone.Spare("claude", noon) {
		t.Error("open without neighbours")
	}
}

func TestAPotThatStartsFullIsNotSpare(t *testing.T) {
	b := newSpareBench(t)
	b.loseLedgerAndSpells()
	b.pot.state.USD = 12 * pace
	b.start(noon)
	for _, after := range []time.Duration{0, time.Hour, 3*time.Hour - time.Second} {
		b.tick(noon.Add(after))
		if b.c.Spare("claude", noon.Add(after)) {
			t.Errorf("open %v after counting began", after)
		}
	}
	if got := b.status(noon.Add(3*time.Hour - time.Second)).EarliestOpenAt; !got.Equal(noon.Add(3 * time.Hour)) {
		t.Errorf("earliest: %v", got)
	}
	b.start(noon.Add(2 * time.Hour))
	b.tick(noon.Add(3 * time.Hour))
	if !b.c.Spare("claude", noon.Add(3*time.Hour)) {
		t.Error("closed after three hours of counted use, as if a restart began the wait again")
	}
	b.enforcing = false
	b.tick(noon.Add(4 * time.Hour))
	b.tick(noon.Add(4*time.Hour + closesWhenUnknownFor))
	b.enforcing = true
	b.tick(noon.Add(5 * time.Hour))
	if b.c.Spare("claude", noon.Add(5*time.Hour)) {
		t.Error("open at once after the limits came back")
	}
}

func TestARestartWithTheLimitsOffForgetsWhatWasCounted(t *testing.T) {
	b := newSpareBench(t)
	b.pot.state.USD = 12 * pace
	b.tick(noon)
	if !b.c.Spare("claude", noon) {
		t.Fatal("not open")
	}
	off := budgetBlock()
	off.Enforce = config.KeyBudgetEnforceOff
	b.c = NewControl(Neighbours{Store: b.store, Pots: b.pot}, b.c.deps)
	b.c.Apply(off, noon)
	b.tick(noon)
	b.store.kill()
	b.start(noon.Add(time.Minute))
	b.tick(noon.Add(time.Hour))
	if status := b.status(noon.Add(time.Hour)); status.Open || *status.ClosedReason != ClosedStale || !status.EarliestOpenAt.Equal(noon.Add(time.Minute+3*time.Hour)) {
		t.Errorf("back on: %+v", status)
	}
}

func TestASpellThatWaitsToBeClosedIsClosedInTheForecast(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.store.failSave = errors.New("disk full")
	b.fill(keep, noon)
	anHourOfPaceLater := noon.Add(time.Hour)
	if status := b.status(noon); !status.Open || *status.USDNow != 0 || status.EarliestOpenAt == nil || !status.EarliestOpenAt.Equal(anHourOfPaceLater) {
		t.Errorf("status: %+v", status)
	}
	if item := b.c.Forecast(1, noon).Providers[0]; *item.SpareNowUSD != 0 || item.SpareOpensAt == nil || !item.SpareOpensAt.Equal(anHourOfPaceLater) {
		t.Errorf("forecast: %+v", item)
	}
}

func TestASpellKeepsItsTimesAcrossRestarts(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open+30, noon)
	opened := noon
	b.store.kill()
	b.pot.state.Known = false
	b.start(noon.Add(time.Minute))
	if b.c.Spare("claude", noon.Add(time.Minute)) {
		t.Error("served before the pot is known")
	}
	if status := b.status(noon.Add(time.Minute)); !status.Since.Equal(noon) || status.USDNow != nil {
		t.Errorf("the status claims to know: %+v", status)
	}
	b.pot.state.Known = true
	b.tick(noon.Add(2 * time.Minute))
	status := b.status(noon.Add(2 * time.Minute))
	if !b.c.Spare("claude", noon.Add(2*time.Minute)) || !status.Open || !status.Since.Equal(opened) || status.LastClosedAt != nil {
		t.Errorf("after the restart: %+v", status)
	}

	closed := noon.Add(time.Hour)
	b.pot.state.LimitedUSDLastHour = 5 * pace
	b.fill(keep-1, closed)
	b.store.kill()
	b.start(noon.Add(2 * time.Hour))
	status = b.status(noon.Add(2 * time.Hour))
	if status.Open || !status.Since.Equal(opened) || !status.LastClosedAt.Equal(closed) || *status.ClosedReason != ClosedSwarmBack {
		t.Errorf("closed, after a restart: %+v", status)
	}

	clockSetBack := noon.Add(-time.Hour)
	b.fill(open, clockSetBack)
	b.fill(open, clockSetBack.Add(3*time.Hour))
	if again := b.status(noon.Add(2 * time.Hour)); !again.Open || again.Since.Equal(opened) || again.ClosedReason != nil || !again.LastClosedAt.Equal(closed) {
		t.Errorf("the next spell has no time of its own: %+v", again)
	}
}

func TestAnOpeningThatCantBeSavedDoesNotHappen(t *testing.T) {
	b := newSpareBench(t)
	b.store.failSave = errors.New("disk full")
	b.fill(open, noon)
	if b.c.Spare("claude", noon) {
		t.Error("open, though a restart would give it another time")
	}
	b.store.failSave = nil
	b.tick(noon.Add(time.Minute))
	if !b.c.Spare("claude", noon.Add(time.Minute)) {
		t.Error("still closed")
	}
}

func TestAClosingCountsAtOnceAndIsSavedOnceItCanBe(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.store.failSave = errors.New("disk full")
	b.fill(0, noon.Add(2*time.Minute))
	if b.c.Spare("claude", noon.Add(2*time.Minute)) {
		t.Error("open below the line")
	}
	b.store.failSave = nil
	b.tick(noon.Add(3 * time.Minute))
	b.start(noon.Add(4 * time.Minute))
	if status := b.status(noon.Add(4 * time.Minute)); status.Open || !status.LastClosedAt.Equal(noon.Add(2*time.Minute)) {
		t.Errorf("after a restart: %+v", status)
	}
}

func TestALongProjectLeavesTheKeepAloneThroughANightAndTheSwarmsReturn(t *testing.T) {
	b := newSpareBench(t)
	type call struct {
		ends          time.Time
		reserve, cost float64
	}
	const callUSD, costsMoreThanReservedUSD, callsAtOnce = 0.3, 0.9, 10
	var flying []call
	var used, lowest float64
	var spells, startedLow int
	wasOpen := false
	begin := time.Date(2026, 12, 25, 22, 0, 0, 0, newYork).UTC()
	back := begin.Add(9 * time.Hour)
	const swarmComesBackAt = 3 * pace
	b.tick(begin)
	lowest = math.Inf(1)
	closedAt := time.Time{}
	for now := begin; now.Before(back.Add(3 * time.Hour)); now = now.Add(20 * time.Second) {
		hours := (20 * time.Second).Hours()
		b.pot.mu.Lock()
		b.pot.state.USD = min(b.pot.state.CapUSD, b.pot.state.USD+pace*hours)
		if !now.Before(back) {
			b.pot.state.USD = max(0, b.pot.state.USD-swarmComesBackAt*hours)
			b.pot.state.LimitedUSDLastHour = swarmComesBackAt * min(1, now.Sub(back).Hours()+hours)
		}
		flying = slices.DeleteFunc(flying, func(c call) bool {
			if c.ends.After(now) {
				return false
			}
			b.pot.reserved -= c.reserve
			b.pot.state.USD -= c.cost
			used += c.cost
			return true
		})
		b.pot.mu.Unlock()
		b.tick(now)
		for len(flying) < callsAtOnce && b.c.Spare("claude", now) {
			b.pot.mu.Lock()
			if b.pot.state.USD-b.pot.reserved <= keep {
				startedLow++
			}
			b.pot.reserved += callUSD
			b.pot.mu.Unlock()
			cost := callUSD
			if len(flying) == 0 {
				cost = costsMoreThanReservedUSD
			}
			flying = append(flying, call{ends: now.Add(5 * time.Minute), reserve: callUSD, cost: cost})
		}
		status := b.status(now)
		if status.Open && !wasOpen {
			spells++
		}
		if !status.Open && wasOpen {
			closedAt = now
		}
		wasOpen = status.Open
		if now.Before(back) && spells > 0 {
			lowest = min(lowest, b.pot.state.USD)
		}
	}
	if startedLow != 0 {
		t.Errorf("%d calls started at or below the keep line", startedLow)
	}
	if lowest < keep-callsAtOnce*costsMoreThanReservedUSD {
		t.Errorf("spare keys drew the pot down to $%.2f, and $%v belong to the swarm", lowest, keep)
	}
	if spells == 0 || used < 6*pace || used > 9*pace-keep+callsAtOnce*costsMoreThanReservedUSD {
		t.Errorf("%d spells used $%.2f", spells, used)
	}
	if status := b.status(back.Add(3 * time.Hour)); status.Open || len(flying) != 0 || closedAt.After(back.Add(time.Hour)) {
		t.Errorf("the swarm is back and spare is open: %+v, closed at %v", status, closedAt)
	}
}

func TestSpareUnderManyCallsAtOnce(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	var gateAdmitsOneAtATime sync.Mutex
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 200 {
				gateAdmitsOneAtATime.Lock()
				if b.c.Spare("claude", noon) {
					b.pot.mu.Lock()
					b.pot.reserved += 0.5
					b.pot.mu.Unlock()
				}
				gateAdmitsOneAtATime.Unlock()
				b.c.Tick(noon)
				b.status(noon)
			}
		})
	}
	group.Wait()
	if left := b.pot.Pot("claude", noon).USD; left > keep || left < keep-0.5 {
		t.Errorf("left $%v", left)
	}
}

func TestTheStatusOfSpare(t *testing.T) {
	b := newSpareBench(t)
	b.pot.state.PaceUSDPerHour = 17.5
	at := time.Date(2026, 12, 26, 10, 0, 0, 0, newYork).UTC()
	b.fill(6.2, at)
	text := func(value any) string {
		data, errMarshal := json.Marshal(value)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		return string(data)
	}
	want := `{"open":false,"since":null,"last_closed_at":null,"closed_reason":null,"usd_now":0,"usd_expected":356.2,` +
		`"expected_until":"2026-12-27T13:00:00Z","opens_at_usd":52.5,"closes_at_usd":35,"earliest_open_at":"2026-12-26T17:38:44Z"}`
	if got := text(b.status(at)); got != want {
		t.Errorf("never opened, 22 hours to the morning\n got %s\nwant %s", got, want)
	}
	b.fill(60, at)
	want = `{"open":true,"since":"2026-12-26T15:00:00Z","last_closed_at":null,"closed_reason":null,"usd_now":25,"usd_expected":410,` +
		`"expected_until":"2026-12-27T13:00:00Z","opens_at_usd":52.5,"closes_at_usd":35,"earliest_open_at":null}`
	if got := text(b.status(at)); got != want {
		t.Errorf("open\n got %s\nwant %s", got, want)
	}
}

func TestTheForecast(t *testing.T) {
	b := newSpareBench(t)
	b.pot.state.LimitedUSDLastHour = pace / 2
	b.fill(open-pace, noon)
	b.levels = []LoginLevels{
		{AuthID: "a", Index: "1", Provider: "claude", Masked: "a…@example.com", ReadAt: noon, FreeResetsKnown: true, FreeResets: 1, FreeUntil: noon.Add(8 * time.Hour)},
		{AuthID: "b", Index: "2", Provider: "claude", Masked: "b…@example.com", ReadAt: noon, FreeResetsKnown: true, FreeResets: 1, FreeUntil: noon.Add(time.Hour)},
		{AuthID: "c", Index: "3", Provider: "claude", Masked: "c…@example.com", ReadAt: noon, FreeResetsKnown: true, FreeResets: 1, FreeUntil: noon.Add(10 * time.Hour)},
		{AuthID: "d", Index: "4", Provider: "claude", Masked: "d…@example.com", ReadAt: noon, FreeResetsKnown: true, FreeUntil: noon.Add(time.Hour)},
		{AuthID: "f", Index: "6", Provider: "claude", Masked: "f…@example.com", ReadAt: noon, FreeUntil: noon.Add(time.Hour)},
		{AuthID: "e", Index: "5", Provider: "codex", Masked: "e…@example.com", ReadAt: noon.Add(-2 * time.Hour)},
	}
	data, errMarshal := json.Marshal(b.c.Forecast(9, noon))
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	want := `{"version":1,"now":"2026-12-25T17:00:00Z","hours":9,"providers":[` +
		`{"provider":"claude","spare_now_usd":0,"spare_expected_usd":90,"spare_opens_at":"2026-12-25T19:00:00Z","limited_expected_usd":220,` +
		`"resets_expiring":[{"login":"b…@example.com","index":"2","at":"2026-12-25T18:00:00Z"},{"login":"a…@example.com","index":"1","at":"2026-12-26T01:00:00Z"}]},` +
		`{"provider":"codex","spare_now_usd":null,"spare_expected_usd":null,"spare_opens_at":null,"limited_expected_usd":null,"resets_expiring":[]}]}`
	if string(data) != want {
		t.Errorf(" got %s\nwant %s", data, want)
	}
	busy := 2 * pace
	b.pot.state.LimitedUSDLastHour = busy
	if item := b.c.Forecast(9, noon).Providers[0]; *item.SpareExpectedUSD != 0 || item.SpareOpensAt != nil {
		t.Errorf("expected though the swarm uses more than its pace: %+v", item)
	}
}

func TestTwoSpellsNeverShareATime(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	first := *b.status(noon).Since
	b.fill(0, noon.Add(time.Minute))
	clockSetBack := noon
	b.fill(open, clockSetBack)
	if second := b.status(noon); !second.Open || !second.Since.After(first) {
		t.Errorf("the second spell: %+v, the first since %v", second, first)
	}
}
