package keybudget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

var monday = time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)

const poll = 5 * time.Minute

type fakeStore struct {
	values map[string]string
	err    error
}

func (s *fakeStore) Load(key string, into any) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	value, found := s.values[key]
	if !found {
		return false, nil
	}
	if err := json.Unmarshal([]byte(value), into); err != nil {
		return true, fmt.Errorf("%w: %w", errUnreadableValue, err)
	}
	return true, nil
}

func (s *fakeStore) Save(key string, value any, _ time.Duration) {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	s.values[key] = string(data)
}

func (s *fakeStore) SaveNow(_ context.Context, key string, value any, ttl time.Duration) error {
	s.Save(key, value, ttl)
	return nil
}

type fakeLedger struct {
	NoLedger
	hours map[string]map[int64]float64
}

func (l *fakeLedger) book(login string, usd float64, at time.Time) {
	if l.hours[login] == nil {
		l.hours[login] = map[int64]float64{}
	}
	l.hours[login][at.Truncate(time.Hour).Unix()] += usd
}

func (l *fakeLedger) Sum(filter Filter, _ time.Time) (spend Spend) {
	for hour, usd := range l.hours[filter.Login] {
		if hour >= filter.Since.Unix() {
			spend.MeterUSD += usd
			spend.USD += 100 * usd
		}
	}
	return spend
}

type meter struct {
	provider, index string
	used            float64
	resetsAt        time.Time
	refilledAt      time.Time
	disabled        bool
	unread          bool
	readAt          time.Time
	shown           float64
	fiveHour        *float64
}

type rig struct {
	now    time.Time
	store  *fakeStore
	feed   *gateFeed
	ledger *fakeLedger
	book   *RateBook
	margin float64
	next   []float64
	prices string
	since  time.Time
	only   string
	meters []*meter
}

func newRig(meters ...*meter) *rig {
	r := &rig{now: monday, store: &fakeStore{values: map[string]string{}}, feed: &gateFeed{}, ledger: &fakeLedger{hours: map[string]map[int64]float64{}}, margin: 1.5, meters: meters}
	r.restart()
	return r
}

func claude(index string) *meter {
	return &meter{provider: "claude", index: index, resetsAt: monday.Add(7 * 24 * time.Hour)}
}

func codex(index string) *meter {
	return &meter{provider: "codex", index: index, resetsAt: monday.Add(7 * 24 * time.Hour)}
}

func (r *rig) restart() {
	r.book = NewRateBook(Deps{Enabled: func(id string) bool {
		for _, m := range r.meters {
			if m.index == id {
				return !m.disabled
			}
		}
		return false
	}}, Neighbours{Store: r.store, Feed: r.feed}, RateSettings{
		Margin: func() float64 {
			if len(r.next) > 0 {
				margin := r.next[0]
				r.next = r.next[1:]
				return margin
			}
			return r.margin
		},
		Prices: func() string { return r.prices },
		Since: func(provider string) time.Time {
			if r.only != "" && r.only != provider {
				return time.Time{}
			}
			return r.since
		},
		Now: func() time.Time { return r.now },
	})
}

func (r *rig) told() (events []Event) {
	for _, event := range r.feed.events {
		if !slices.ContainsFunc(events, func(earlier Event) bool { return earlier.ID == event.ID }) {
			events = append(events, event)
		}
	}
	return events
}

func (r *rig) use(m *meter, usd, points float64) {
	r.ledger.book(m.index, usd, r.now)
	m.used = min(100, m.used+points)
}

func (r *rig) poll() {
	r.now = r.now.Add(poll)
	var levels []LoginLevels
	for _, m := range r.meters {
		if !m.unread && !m.disabled {
			m.readAt, m.shown = r.now, math.Floor(m.used)
		}
		login := LoginLevels{
			AuthID: m.index, Index: m.index, Provider: m.provider, ReadAt: m.readAt, RefilledAt: m.refilledAt,
			Levels: []Level{{Window: Window7d, Used: m.shown, ResetsAt: m.resetsAt}},
		}
		if m.fiveHour != nil {
			login.Levels = append(login.Levels, Level{Window: Window5h, Used: *m.fiveHour, ResetsAt: m.resetsAt})
		}
		levels = append(levels, login)
	}
	r.book.Observe(levels, r.ledger, r.now)
}

func (r *rig) elevenPoints(m *meter, usdPerPoint float64) {
	if m.used > 88 {
		m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour)
		r.poll()
	}
	for range 22 {
		r.use(m, usdPerPoint/2, 0.5)
		r.poll()
	}
}

func (r *rig) rate(t *testing.T, m *meter) float64 {
	t.Helper()
	usd, known := r.book.PerPercent(m.index, Window7d)
	if !known {
		t.Fatalf("no rate for %s", m.index)
	}
	return usd
}

func near(got, want, by float64) bool { return math.Abs(got-want) <= by }

func TestClaudeStartsAtTheConstantAndThenGoesByItsOwnBlocks(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	if _, known := r.book.PerPercent("a", Window7d); known {
		t.Fatal("a login nobody has read has a rate")
	}
	r.poll()
	if got := r.rate(t, m); got != 28 {
		t.Fatalf("start = %v", got)
	}
	for range 20 {
		r.use(m, 15, 0.5)
		r.poll()
	}
	if got := r.rate(t, m); !near(got, 30, 0.01) {
		t.Fatalf("after ten points at $30 = %v", got)
	}
	r.now = r.now.Add(learnFor)
	r.poll()
	r.poll()
	if got := r.rate(t, m); !near(got, 30, 0.01) {
		t.Fatalf("idle for seven days = %v: its own last blocks are gone", got)
	}
}

func TestCodexHasNoRateUntilItsFirstBlock(t *testing.T) {
	m := codex("c")
	r := newRig(m)
	r.poll()
	for range 19 {
		r.use(m, 4, 0.5)
		r.poll()
	}
	if _, known := r.book.PerPercent("c", Window7d); known {
		t.Fatal("a rate before the first block")
	}
	r.use(m, 4, 0.5)
	r.poll()
	if got := r.rate(t, m); !near(got, 8, 0.01) {
		t.Fatalf("rate = %v", got)
	}
	if check := r.book.Check("codex"); check.Blocks != 0 {
		t.Fatalf("the first block was judged: %+v", check)
	}
	r.now = r.now.Add(2 * learnFor)
	r.poll()
	if got := r.rate(t, m); !near(got, 8, 0.01) {
		t.Fatalf("after two quiet weeks = %v: one odd block could now set the rate alone", got)
	}
}

func TestEachLoginLearnsItsOwnRate(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	for range 60 {
		r.use(a, 5, 0.5)
		r.use(b, 10, 0.5)
		r.poll()
	}
	if x, y := r.rate(t, a), r.rate(t, b); !near(x, 10, 0.01) || !near(y, 20, 0.01) {
		t.Fatalf("rates = %v, %v", x, y)
	}
}

func TestCheckAgainstMetersWhoseTruthIsKnown(t *testing.T) {
	steady := func(factor float64) func(int) float64 { return func(int) float64 { return 28 * factor } }
	alternating := func(factor float64) func(int) float64 {
		return func(i int) float64 {
			if i%2 == 0 {
				return 28 * factor
			}
			return 28 / factor
		}
	}
	for name, tc := range map[string]struct {
		usd   func(block int) float64
		ready bool
	}{
		"honest":                          {steady(1), true},
		"1.4 times off":                   {steady(1.4), true},
		"swings by 1.2":                   {alternating(1.2), true},
		"1.6 times off until learned":     {steady(1.6), true},
		"swings by 1.6":                   {alternating(1.6), false},
		"swings by 1.7":                   {alternating(1.7), false},
		"the ledger misses a third":       {steady(1 / 1.45), true},
		"the ledger misses it all":        {steady(0), false},
		"drifts away faster than learned": {func(i int) float64 { return 28 * math.Pow(1.5, float64(i)) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := claude("a")
			r := newRig(m)
			r.poll()
			for i := range 11 {
				if check := r.book.Check("claude"); check.Blocks < checkBlocks && check.Ready {
					t.Fatalf("ready after %d blocks", check.Blocks)
				}
				r.elevenPoints(m, tc.usd(i))
			}
			check := r.book.Check("claude")
			if check.Ready != tc.ready || check.Blocks != 10 || check.Needed != 9 || check.Margin != 1.5 {
				t.Fatalf("check = %+v", check)
			}
			if check.Ready != (check.MarginThatPasses > 0 && check.MarginThatPasses <= 1.5) {
				t.Fatalf("ready %v at a margin that passes of %v", check.Ready, check.MarginThatPasses)
			}
		})
	}
}

func TestCheckNeedsNineOfTheLastTenBlocks(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for i := range 10 {
		usd, twoBadOnesAmongTen := 28.0, i == 2 || i == 5
		if twoBadOnesAmongTen {
			usd = 112
		}
		r.elevenPoints(m, usd)
	}
	if check := r.book.Check("claude"); check.Ready || check.Good > 8 {
		t.Fatalf("check = %+v", check)
	}
	for range 10 {
		r.elevenPoints(m, r.rate(t, m))
	}
	if check := r.book.Check("claude"); !check.Ready || check.Good != 10 {
		t.Fatalf("check = %+v", check)
	}
}

func TestOnceReadyItStaysOnAndSaysSinceWhenItFails(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.elevenPoints(m, 28)
	}
	if check := r.book.Check("claude"); !check.Ready || !check.FailingSince.IsZero() {
		t.Fatalf("check = %+v", check)
	}
	for r.book.Check("claude").FailingSince.IsZero() {
		r.elevenPoints(m, 200)
	}
	since := r.book.Check("claude").FailingSince
	if since.After(r.now) || r.now.Sub(since) > 22*poll {
		t.Fatalf("failing since %s at %s", since, r.now)
	}
	r.restart()
	if check := r.book.Check("claude"); !check.Ready || !check.FailingSince.Equal(since) || check.Blocks != 10 {
		t.Fatalf("after a restart = %+v", check)
	}
	r.elevenPoints(m, 200)
	if got := r.book.Check("claude").FailingSince; !got.Equal(since) {
		t.Fatalf("the spell moved from %s to %s", since, got)
	}
	for range 12 {
		r.elevenPoints(m, r.rate(t, m))
	}
	if check := r.book.Check("claude"); !check.Ready || !check.FailingSince.IsZero() {
		t.Fatalf("after it recovered = %+v", check)
	}
}

func TestRestartInsideABlockLosesNothing(t *testing.T) {
	run := func(restart bool) (float64, CheckState) {
		m := claude("a")
		r := newRig(m)
		r.poll()
		for i := range 70 {
			r.use(m, 6, 0.5)
			r.poll()
			if restart && i%7 == 0 {
				r.restart()
			}
		}
		return r.rate(t, m), r.book.Check("claude")
	}
	rate, check := run(false)
	againRate, again := run(true)
	if rate != againRate || check != again || check.Blocks != 3 {
		t.Fatalf("%v %+v, with restarts %v %+v", rate, check, againRate, again)
	}
}

func TestUseOutsideTheGatewayTeachesNothingButCountsInTheCheck(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.use(m, 9, 0.5)
		r.poll()
	}
	r.use(m, 1, 5)
	r.poll()
	if got := r.rate(t, m); got != 28 {
		t.Fatalf("rate = %v", got)
	}
	check := r.book.Check("claude")
	if check.Blocks != 1 || check.Good != 0 || check.OutsideUse != 1 || r.book.OutsideUse("a") != 1 {
		t.Fatalf("check = %+v, login %d", check, r.book.OutsideUse("a"))
	}
	r.now = r.now.Add(learnFor)
	r.poll()
	r.poll()
	if r.book.OutsideUse("a") != 0 || r.book.Check("claude").OutsideUse != 1 {
		t.Fatalf("a week later: login %d, check %+v", r.book.OutsideUse("a"), r.book.Check("claude"))
	}
}

func TestAProviderUsedOutsideNeverPasses(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 30 {
		if m.used > 85 {
			m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour)
			r.poll()
		}
		for range 6 {
			r.use(m, 7.5, 0.5)
			r.poll()
		}
		r.use(m, 0, 8)
		r.poll()
	}
	if check := r.book.Check("claude"); check.Ready || check.Blocks != 10 || check.OutsideUse != 10 {
		t.Fatalf("check = %+v", check)
	}
}

func TestSlowUseOutsideTheGatewayIsSeenWhenTheBlockCloses(t *testing.T) {
	for _, usdPerPoint := range []float64{0, 9} {
		m := claude("a")
		r := newRig(m)
		r.poll()
		for range 10 {
			r.use(m, 28, 1)
			r.poll()
		}
		for range 200 {
			if m.used > 98 {
				m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour)
				r.poll()
			}
			r.use(m, usdPerPoint, 1)
			r.poll()
		}
		check := r.book.Check("claude")
		if check.Ready || check.Good != 0 || check.Blocks != 10 || check.OutsideUse != 10 || !near(r.rate(t, m), 28, 0.01) {
			t.Errorf("at $%v a point: rate %v, check %+v", usdPerPoint, r.rate(t, m), check)
		}
	}
}

func TestWhatIsUseOutsideTheGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		usd, points float64
		outside     int
	}{
		"three points on no dollars":                       {0, 3, 1},
		"three points on under a third of the dollars":     {11, 3, 1},
		"three points on more than a third of the dollars": {16, 3, 0},
		"two points on no dollars":                         {0, 2, 0},
	} {
		for whose, earlierBlocks := range map[string]int{"its own blocks": 1, "this block's average": 0} {
			m := claude("a")
			r := newRig(m)
			r.poll()
			for range 10 * earlierBlocks {
				r.use(m, 15, 1)
				r.poll()
			}
			r.use(m, tc.usd, tc.points)
			r.poll()
			for m.used < float64(10*earlierBlocks+10) {
				r.use(m, 15, 1)
				r.poll()
			}
			if check := r.book.Check("claude"); check.Blocks != earlierBlocks+1 || check.OutsideUse != tc.outside {
				t.Errorf("%s, against %s: %+v", name, whose, check)
			}
		}
	}
}

func TestOneJumpOnNoDollarsIsEnough(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for _, usd := range []float64{0, 60, 60, 60} {
		r.use(m, usd, 3)
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 1 || check.OutsideUse != 1 {
		t.Fatalf("check = %+v", check)
	}
}

func TestAJumpIsStillKnownAfterARestart(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	r.use(m, 0, 4)
	r.poll()
	r.restart()
	for range 6 {
		r.use(m, 100, 1)
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 1 || check.OutsideUse != 1 {
		t.Fatalf("check = %+v", check)
	}
}

func TestAWholeBlockOnNoDollarsIsUseOutsideTheGateway(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.use(m, 0, 1)
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 1 || check.Good != 0 || check.OutsideUse != 1 || r.rate(t, m) != 28 {
		t.Fatalf("rate %v, check %+v", r.rate(t, m), check)
	}
}

func TestALoginWithoutABlockGoesByWhatTheOthersLearned(t *testing.T) {
	a, b, c := claude("a"), claude("b"), claude("c")
	r := newRig(a, b, c)
	r.poll()
	r.elevenPoints(a, 60)
	if x, y := r.rate(t, b), r.rate(t, c); !near(x, 60, 0.01) || !near(y, 60, 0.01) {
		t.Fatalf("after the first block of another login = %v, %v", x, y)
	}
	r.elevenPoints(b, 50)
	r.elevenPoints(b, 50)
	if x, y, z := r.rate(t, a), r.rate(t, b), r.rate(t, c); !near(x, 60, 0.01) || !near(y, 50, 0.01) || !near(z, (60+2*50)/3.0, 0.01) {
		t.Fatalf("rates = %v, %v and, by dollars over points, %v", x, y, z)
	}
	if check := r.book.Check("claude"); check.Blocks != 3 || check.Good != 2 {
		t.Fatalf("check = %+v", check)
	}
}

func TestAStartThatIsOffCostsTheProviderOneBlock(t *testing.T) {
	for _, usdPerPoint := range []float64{10, 57, 90} {
		meters := []*meter{claude("a"), claude("b"), claude("c"), claude("d"), claude("e")}
		r := newRig(meters...)
		r.poll()
		for range 30 {
			for _, m := range meters {
				r.use(m, usdPerPoint, 1)
			}
			r.poll()
		}
		check := r.book.Check("claude")
		if check.Blocks != 10 || check.Good != 10 || !check.Ready {
			t.Errorf("at $%v a point, the last ten: %+v", usdPerPoint, check)
		}
		r = newRig(meters...)
		r.poll()
		for _, m := range meters {
			m.used = 0
			r.poll()
			r.elevenPoints(m, usdPerPoint)
		}
		if check = r.book.Check("claude"); check.Blocks != 5 || check.Good != 4 {
			t.Errorf("at $%v a point, the first block of each login: %+v", usdPerPoint, check)
		}
	}
}

func TestABorrowedRateStopsNoFirstBlockFromTeaching(t *testing.T) {
	large, small := claude("large"), claude("small")
	r := newRig(large, small)
	r.poll()
	r.elevenPoints(large, 57)
	for range 4 {
		r.use(small, 3*2.85, 3)
		r.poll()
	}
	if got := r.rate(t, small); !near(got, 2.85, 0.01) || r.book.OutsideUse("small") != 0 {
		t.Fatalf("a plan of a twentieth: rate %v, used outside %d times", got, r.book.OutsideUse("small"))
	}
	r.elevenPoints(small, 2.85)
	if check := r.book.Check("claude"); check.Blocks != 3 || check.Good != 1 {
		t.Fatalf("check = %+v", check)
	}
}

func TestFromTheTimeAPercentChangesItsWorthNothingEarlierCounts(t *testing.T) {
	a, b, fiveHour := claude("a"), claude("b"), 0.0
	a.fiveHour = &fiveHour
	r := newRig(a, b)
	r.poll()
	for range 15 {
		fiveHour++
		r.use(a, 57, 1)
		r.poll()
	}
	r.use(b, 0, 10)
	r.poll()
	if _, known := r.book.PerPercent("a", Window5h); !known || r.book.OutsideUse("b") != 1 {
		t.Fatal("no 5-hour rate, or no use outside")
	}
	r.since = r.now.Add(time.Hour)
	r.poll()
	if at, usd, ahead := r.book.ChangeAhead("claude", r.now); !ahead || !at.Equal(r.since) || usd != 28 {
		t.Fatalf("announced: %v %v %v", at, usd, ahead)
	}
	if check := r.book.Check("claude"); !near(r.rate(t, a), 57, 0.01) || check.Blocks != 2 {
		t.Fatalf("before its time: rate %v, check %+v", r.rate(t, a), check)
	}

	r.now = r.since
	if x, y := r.rate(t, a), r.rate(t, b); x != 28 || y != 28 {
		t.Fatalf("at its time, before the next reading: %v, %v", x, y)
	}
	if usd, known := r.book.PerPercent("a", Window5h); known || r.book.OutsideUse("b") != 0 {
		t.Fatalf("at its time the 5-hour rate is %v, use outside %d", usd, r.book.OutsideUse("b"))
	}
	if _, _, ahead := r.book.ChangeAhead("claude", r.now); ahead {
		t.Fatal("still ahead at its time")
	}
	r.use(a, 5*28, 5)
	r.poll()
	if check := r.book.Check("claude"); r.rate(t, a) != 28 || check.Blocks != 0 || r.book.OutsideUse("b") != 0 {
		t.Fatalf("rate %v, and the block that spans it isn't dropped: %+v", r.rate(t, a), check)
	}
	for range 10 {
		r.use(a, 30, 1)
		r.poll()
	}
	r.restart()
	r.poll()
	if check := r.book.Check("claude"); !near(r.rate(t, a), 30, 0.01) || !near(r.rate(t, b), 30, 0.01) || check.Blocks != 1 || check.Good != 1 {
		t.Fatalf("a block later, and restarted: rate %v, check %+v", r.rate(t, a), check)
	}
	r.since = time.Time{}
	r.poll()
	if check := r.book.Check("claude"); !near(r.rate(t, a), 30, 0.01) || check.Blocks != 1 {
		t.Fatalf("with the setting gone: rate %v, check %+v", r.rate(t, a), check)
	}
}

func TestTheWorthChangesOverByTheClockThatEndsTheAnnouncement(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	r.elevenPoints(m, 57)
	r.use(m, 0, 10)
	r.poll()
	date := r.now.Add(time.Hour)
	r.since = date
	for _, tc := range []struct {
		at      time.Duration
		ahead   bool
		worth   float64
		blocks  int
		outside int
	}{{-time.Second, true, 57, 2, 1}, {0, false, 28, 0, 0}, {time.Second, false, 28, 0, 0}} {
		r.now = date.Add(tc.at)
		_, _, ahead := r.book.ChangeAhead("claude", r.now)
		got, check, outside := r.rate(t, m), r.book.Check("claude"), r.book.OutsideUse("a")
		if ahead != tc.ahead || !near(got, tc.worth, 0.01) || check.Blocks != tc.blocks || outside != tc.outside {
			t.Errorf("%s from the date, with no reading since: ahead %v, worth %v, use outside %d, check %+v", tc.at, ahead, got, outside, check)
		}
	}
}

func TestATimeInThePastKeepsWhatBeganAfterIt(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	tens := func(usd float64) {
		for range 10 {
			r.use(m, usd, 1)
			r.poll()
		}
	}
	tens(57)
	changed := r.now.Add(time.Minute)
	tens(40)
	tens(30)
	r.use(m, 5*30, 5)
	r.poll()
	r.since = changed
	if check := r.book.Check("claude"); r.rate(t, m) != 28 || check.Blocks != 0 {
		t.Fatalf("before the next poll: rate %v, check %+v", r.rate(t, m), check)
	}
	r.poll()
	if check := r.book.Check("claude"); !near(r.rate(t, m), 30, 0.01) || check.Blocks != 0 {
		t.Fatalf("rate %v, and a block judged by what no longer counts stays: %+v", r.rate(t, m), check)
	}
	r.use(m, 5*30, 5)
	r.poll()
	if check := r.book.Check("claude"); check.Blocks != 1 || check.Good != 1 {
		t.Fatalf("the block that was open since is lost: %+v", check)
	}
}

func TestATimeNamedLateEndsTheFailureTheChangeCaused(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.elevenPoints(m, 57)
	}
	changed := r.now
	for r.book.Check("claude").FailingSince.IsZero() {
		r.elevenPoints(m, 28.5)
	}
	if r.book.Check("claude").Jump == (RateJump{}) {
		t.Fatalf("no jump: %+v", r.book.Check("claude"))
	}
	r.since = changed.Add(poll)
	r.poll()
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 0 || !check.FailingSince.IsZero() || check.Jump != (RateJump{}) || !near(r.rate(t, m), 28.5, 0.5) {
		t.Fatalf("rate %v, check %+v", r.rate(t, m), check)
	}
}

func (r *rig) blocks(count int, usdPerPoint float64, meters ...*meter) {
	for range count {
		for _, m := range meters {
			if m.used > 85 {
				m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour)
				r.poll()
			}
			r.points(m, 10, usdPerPoint)
		}
	}
}

func (r *rig) points(m *meter, count int, usdPerPoint float64) {
	for range count {
		r.use(m, usdPerPoint, 1)
		r.poll()
	}
}

func TestAWorthThatChangesUnannouncedIsToldOnce(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(1, 28.5, a)
	if check := r.book.Check("claude"); !check.Ready || check.Good != 9 || check.Jump != (RateJump{}) || len(r.told()) != 0 {
		t.Fatalf("after one bad block: %+v", check)
	}
	r.restart()
	r.blocks(1, 28.5, b)
	check := r.book.Check("claude")
	jump := check.Jump
	if !near(jump.FromUSD, 57, 0.01) || !near(jump.ToUSD, 28.5, 0.01) || !jump.Since.Equal(check.FailingSince) {
		t.Fatalf("check %+v", check)
	}
	r.feed.events = nil
	r.restart()
	if again := r.book.Check("claude").Jump; again != jump || len(r.told()) != 1 {
		t.Fatalf("restarted, before the first poll: %+v, was %+v", again, jump)
	}
	r.blocks(1, 28.5, a)
	if again := r.book.Check("claude").Jump; again != jump {
		t.Fatalf("restarted: %+v, was %+v", again, jump)
	}
	passAgain := func() {
		for range 12 {
			r.blocks(1, r.rate(t, a), a)
		}
		if check := r.book.Check("claude"); !check.FailingSince.IsZero() || check.Jump != (RateJump{}) {
			t.Fatalf("after it passes again: %+v", check)
		}
	}
	passAgain()
	r.restart()
	r.blocks(2, 28.5, b)
	if late := r.book.Check("claude"); late.FailingSince.IsZero() || late.Jump != (RateJump{}) {
		t.Fatalf("a slow login that learns of it late: %+v", late)
	}
	told := r.told()
	if len(told) != 1 || told[0].Kind != EventRateJump || told[0].Provider != "claude" || told[0].Key != "" || told[0].ID == "" || !told[0].At.Equal(jump.Since) ||
		told[0].Detail["from_usd"] != jump.FromUSD || told[0].Detail["to_usd"] != jump.ToUSD || told[0].Detail["since"] != jump.Since {
		t.Fatalf("told %+v", told)
	}
	passAgain()
	r.blocks(2, 2*r.rate(t, a), a)
	if back := r.book.Check("claude").Jump; back.ToUSD < back.FromUSD || len(r.told()) != 2 {
		t.Fatalf("back up: %+v, told %+v", back, r.told())
	}
}

func TestASecondChangeIsToldWhileTheFirstStillShows(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(6, 28.5, a, b)
	first := r.book.Check("claude").Jump
	if first == (RateJump{}) || len(r.told()) != 1 {
		t.Fatalf("the first: %+v, told %+v", first, r.told())
	}
	r.blocks(2, 14.25, a)
	second := r.book.Check("claude").Jump
	if !near(second.ToUSD, 14.25, 0.01) || !second.Since.After(first.Since) || len(r.told()) != 2 || r.told()[1].Detail["to_usd"] != second.ToUSD {
		t.Fatalf("the second: %+v, told %+v", second, r.told())
	}
}

func TestALaterFallToAWorthToldBeforeIsToldAgain(t *testing.T) {
	busy, slow := claude("busy"), claude("slow")
	r := newRig(busy, slow)
	r.poll()
	r.blocks(5, 57, busy, slow)
	r.blocks(2, 28.5, busy)
	r.now = r.now.Add(8 * 24 * time.Hour)
	r.poll()
	r.blocks(12, 28.5, busy)
	r.now = r.now.Add(8 * 24 * time.Hour)
	r.poll()
	r.blocks(12, 40, busy)
	if check := r.book.Check("claude"); !check.FailingSince.IsZero() || check.Jump != (RateJump{}) || len(r.told()) != 1 {
		t.Fatalf("after a rise within the margin: %+v, told %+v", check, r.told())
	}
	r.now = r.now.Add(8 * 24 * time.Hour)
	r.poll()
	r.blocks(6, 40, busy)
	before := r.now
	r.restart()
	r.blocks(2, 20, busy)
	jump := r.book.Check("claude").Jump
	if !near(jump.ToUSD, 20, 0.01) || jump.FromUSD > 40.01 || !jump.Since.After(before) || len(r.told()) != 2 {
		t.Fatalf("the later fall: %+v, told %+v", jump, r.told())
	}
	r.blocks(2, 20, slow)
	r.blocks(2, 20, busy)
	if again := r.book.Check("claude").Jump; again != jump || len(r.told()) != 2 {
		t.Fatalf("the same fall again: %+v, told %+v", again, r.told())
	}
}

func TestAChangeAfterAReturnNobodySawIsTold(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(2, 28.5, a, b)
	r.blocks(12, 57, a, b)
	if check := r.book.Check("claude"); !check.FailingSince.IsZero() || len(r.told()) != 1 {
		t.Fatalf("after the return: %+v, told %+v", check, r.told())
	}
	before := r.now
	r.blocks(2, 28.5, a, b)
	if jump := r.book.Check("claude").Jump; !jump.Since.After(before) || len(r.told()) != 2 {
		t.Fatalf("the next fall: %+v, told %+v", jump, r.told())
	}
}

func TestOneChangeIsToldOnceForLoginsOnDifferentPlans(t *testing.T) {
	large, small := claude("large"), claude("small")
	r := newRig(large, small)
	r.poll()
	r.blocks(1, 57, large)
	r.blocks(1, 14.25, small)
	r.blocks(8, 57, large)
	r.blocks(8, 14.25, small)
	for _, m := range []*meter{large, small, large, large, small, small, large, small} {
		if m == large {
			r.blocks(1, 28.5, large)
		} else {
			r.blocks(1, 7.125, small)
		}
	}
	if told := r.told(); len(told) != 1 || r.book.Check("claude").Jump == (RateJump{}) {
		t.Fatalf("told %+v", told)
	}
}

func TestAPollGoesByOneMargin(t *testing.T) {
	a := claude("a")
	r := newRig(a)
	r.poll()
	r.blocks(10, 57, a)
	r.blocks(1, 28.5, a)
	r.points(a, 9, 28.5)
	r.use(a, 28.5, 1)
	r.next = []float64{1.5, 100, 100, 100}
	r.poll()
	r.next = nil
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || check.Jump == (RateJump{}) {
		t.Fatalf("check %+v", check)
	}
}

func TestAJumpSeenOnlyWithAHigherMarginOutlivesACrash(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(1, 57/1.9, a)
	r.blocks(1, 57/2.9, b)
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || check.Jump != (RateJump{}) {
		t.Fatalf("by different factors: %+v", check)
	}
	a.unread, b.unread, r.margin = true, true, 1.8
	r.poll()
	jump := r.book.Check("claude").Jump
	r.feed.events = nil
	r.restart()
	if again := r.book.Check("claude").Jump; jump == (RateJump{}) || again != jump || len(r.told()) != 1 {
		t.Fatalf("restarted: %+v, was %+v, told %+v", again, jump, r.told())
	}
}

func TestASlowLoginThatMissedAChangeHidesNoLaterOne(t *testing.T) {
	for name, blocksBefore := range map[string]int{"a busy week before": 6, "a quiet week before": 2} {
		for to, usdPerPoint := range map[string]float64{"down": 20, "up": 90} {
			busy, slow := claude("busy"), claude("slow")
			r := newRig(busy, slow)
			r.poll()
			r.blocks(5, 57, busy, slow)
			r.blocks(2, 28.5, busy)
			r.now = r.now.Add(8 * 24 * time.Hour)
			r.poll()
			r.blocks(12, 28.5, busy)
			r.now = r.now.Add(8 * 24 * time.Hour)
			r.poll()
			r.blocks(12, 40, busy)
			r.now = r.now.Add(8 * 24 * time.Hour)
			r.poll()
			r.blocks(blocksBefore, 40, busy)
			before := r.now
			r.blocks(1, usdPerPoint, busy, slow)
			if jump := r.book.Check("claude").Jump; jump != (RateJump{}) {
				t.Errorf("%s, %s: an old jump shows again: %+v", name, to, jump)
			}
			r.blocks(2, usdPerPoint, busy, slow)
			if jump := r.book.Check("claude").Jump; !near(jump.FromUSD, 40, 0.01) || !near(jump.ToUSD, usdPerPoint, 0.01) || !jump.Since.After(before) || len(r.told()) != 2 {
				t.Errorf("%s, %s: %+v, told %+v", name, to, jump, r.told())
			}
		}
	}
}

func TestTheFirstBlockOfAChangeIsNoKnowledgeYet(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 28.5, a, b)
	r.blocks(1, 57, a, b)
	r.blocks(2, 57, b)
	r.blocks(14, 57, a)
	if check := r.book.Check("claude"); !check.FailingSince.IsZero() || len(r.told()) != 1 {
		t.Fatalf("after the first change: %+v, told %+v", check, r.told())
	}
	r.blocks(1, 114, b)
	r.restart()
	r.blocks(1, 114, b)
	if jump := r.book.Check("claude").Jump; !near(jump.FromUSD, 57, 0.01) || !near(jump.ToUSD, 114, 0.01) || len(r.told()) != 2 {
		t.Fatalf("the second: %+v, told %+v", jump, r.told())
	}
}

func TestUseOutsideTheGatewayCostsALoginNoKnowledge(t *testing.T) {
	busy, slow := claude("busy"), claude("slow")
	r := newRig(busy, slow)
	r.poll()
	r.blocks(10, 57, busy)
	r.blocks(1, 57, slow)
	r.blocks(1, 7, slow)
	if r.book.OutsideUse("slow") != 1 || len(r.told()) != 0 {
		t.Fatalf("used outside %d times, told %+v", r.book.OutsideUse("slow"), r.told())
	}
	r.blocks(1, 28.5, busy, slow)
	if jump := r.book.Check("claude").Jump; !near(jump.FromUSD, 57, 0.01) || !near(jump.ToUSD, 28.5, 0.01) || len(r.told()) != 1 {
		t.Fatalf("the change after it: %+v, told %+v", jump, r.told())
	}
}

func TestAGoodBlockHidesNoJump(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(8, 57, a)
	r.blocks(5, 57, b)
	r.blocks(1, 28.5, a, b)
	r.blocks(2, 28.5, a)
	r.blocks(14, 28.5, b)
	if check := r.book.Check("claude"); !check.FailingSince.IsZero() || len(r.told()) != 1 {
		t.Fatalf("after the first change: %+v, told %+v", check, r.told())
	}
	r.blocks(1, 73.5, b)
	good := r.book.Check("claude").Good
	r.blocks(2, 73.5, a)
	if check := r.book.Check("claude"); check.Good != good || !check.FailingSince.IsZero() {
		t.Fatalf("the blocks of a login that still knows the old worth: %+v", check)
	}
	r.blocks(1, 73.5, b)
	if jump := r.book.Check("claude").Jump; !near(jump.FromUSD, 28.5, 0.01) || !near(jump.ToUSD, 73.5, 0.01) || len(r.told()) != 2 {
		t.Fatalf("the second change: %+v, told %+v", jump, r.told())
	}
}

func TestAReturnThatNoBlockFailsOnIsLearned(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(3, 28.5, a, b)
	r.blocks(10, 57, a, b)
	if check := r.book.Check("claude"); check.Good != 10 || len(r.told()) != 1 {
		t.Fatalf("after the return: %+v, told %+v", check, r.told())
	}
	r.blocks(1, 28.5, a, b)
	if jump := r.book.Check("claude").Jump; !near(jump.ToUSD, 28.5, 0.01) || jump.FromUSD < 45 || len(r.told()) != 2 {
		t.Fatalf("halved again: %+v, told %+v", jump, r.told())
	}
}

func TestGoodBlocksTellNoJumpWhenOthersFailTheCheck(t *testing.T) {
	a, small, smaller := claude("a"), claude("small"), claude("smaller")
	r := newRig(a, small, smaller)
	r.poll()
	r.blocks(10, 57, a)
	r.blocks(20, 28.5, a)
	r.blocks(2, 45, a)
	if check := r.book.Check("claude"); check.Good != 10 || len(r.told()) != 1 {
		t.Fatalf("after two good blocks: %+v, told %+v", check, r.told())
	}
	r.blocks(1, 14, small, smaller)
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || check.Jump != (RateJump{}) || len(r.told()) != 1 {
		t.Fatalf("check %+v, told %+v", check, r.told())
	}
}

func TestAChangeReadInAnotherOrderIsToldOnce(t *testing.T) {
	logins := []*meter{claude("a"), claude("b"), claude("c"), claude("d")}
	r := newRig(logins...)
	r.poll()
	r.blocks(5, 57, logins...)
	latest := r.now.Add(poll)
	for i, m := range logins {
		r.use(m, 285, 10)
		m.unread, m.shown, m.readAt = true, math.Floor(m.used), latest.Add(-time.Duration(i)*time.Minute)
	}
	r.poll()
	jump := r.book.Check("claude").Jump
	if !near(jump.ToUSD, 28.5, 0.01) || !jump.Since.Equal(latest) {
		t.Fatalf("jump %+v, the latest reading is from %s", jump, latest)
	}
	r.poll()
	if again := r.book.Check("claude").Jump; again != jump || len(r.told()) != 1 {
		t.Fatalf("a poll later: %+v, told %+v", again, r.told())
	}
}

func TestRatesSinceTheJumpDropsAllOfTheOldWorth(t *testing.T) {
	slow, busy := claude("slow"), claude("busy")
	r := newRig(slow, busy)
	r.poll()
	r.blocks(5, 57, slow, busy)
	r.points(slow, 2, 57)
	r.blocks(3, 57, busy)
	r.points(slow, 8, 28.5)
	r.blocks(1, 28.5, busy)
	jump := r.book.Check("claude").Jump
	if jump == (RateJump{}) {
		t.Fatalf("check %+v", r.book.Check("claude"))
	}
	r.points(busy, 5, 28.5)
	r.since = jump.Since
	r.poll()
	if s, b := r.rate(t, slow), r.rate(t, busy); s != 28 || b != 28 {
		t.Fatalf("slow %v, busy %v: some of the old worth stays", s, b)
	}
	r.points(busy, 5, 28.5)
	if check := r.book.Check("claude"); check.Blocks != 1 || check.Good != 1 || check.Jump != (RateJump{}) || !near(r.rate(t, busy), 28.5, 0.01) {
		t.Fatalf("the block that was open since: check %+v, busy %v", check, r.rate(t, busy))
	}
	r.since = r.now.Add(time.Minute)
	r.blocks(5, 57, slow, busy)
	r.blocks(1, 28.5, slow, busy)
	if again := r.book.Check("claude").Jump; !near(again.ToUSD, 28.5, 0.01) || len(r.told()) != 2 {
		t.Fatalf("the same worth again, after a time was named: %+v, told %+v", again, r.told())
	}
}

func TestNewLoginsOnASmallerPlanAreNoJump(t *testing.T) {
	a, b, small, smaller := claude("a"), claude("b"), claude("small"), claude("smaller")
	r := newRig(a, b, small, smaller)
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(1, 14.25, small, smaller)
	r.restart()
	r.poll()
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || check.Jump != (RateJump{}) || len(r.told()) != 0 {
		t.Fatalf("check %+v, told %+v", check, r.told())
	}
}

func TestANewLoginBetweenTheTwoBlocksHidesNoJump(t *testing.T) {
	known, added := claude("known"), claude("added")
	r := newRig(known, added)
	r.poll()
	r.blocks(10, 57, known)
	r.blocks(1, 28.5, known)
	r.blocks(1, 28.5, added)
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || check.Jump != (RateJump{}) {
		t.Fatalf("after the new login's first block: %+v", check)
	}
	r.restart()
	r.blocks(1, 28.5, known)
	if jump := r.book.Check("claude").Jump; !near(jump.ToUSD, 28.5, 0.01) || len(r.told()) != 1 {
		t.Fatalf("jump %+v, told %+v", jump, r.told())
	}
}

func TestATimeBeforeTheToldJumpLetsTheNextOneBeTold(t *testing.T) {
	a := claude("a")
	r := newRig(a)
	r.poll()
	r.blocks(10, 57, a)
	fell := r.now
	r.blocks(2, 28.5, a)
	if len(r.told()) != 1 {
		t.Fatalf("told %+v", r.told())
	}
	r.since = fell
	r.poll()
	r.blocks(2, 14.25, a)
	if jump := r.book.Check("claude").Jump; !near(jump.ToUSD, 14.25, 0.01) || len(r.told()) != 2 {
		t.Fatalf("jump %+v, told %+v", jump, r.told())
	}
}

func TestALessonThatBeganAtTheMomentCounts(t *testing.T) {
	lessons := []lesson{{From: monday.Add(-time.Second), USD: 1}, {From: monday, USD: 2}, {From: monday.Add(time.Second), USD: 3}}
	if known := knowledgeFrom(monday, lessons); len(known) != 2 || known[0].USD != 2 {
		t.Fatalf("known %+v", known)
	}
}

func TestAJumpSeenOnlyWithALowerMarginSaysWhenItWas(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.margin = 3
	r.poll()
	r.blocks(5, 57, a, b)
	r.blocks(1, 28.5, a, b)
	closed := r.now
	r.restart()
	r.margin = 1.5
	r.poll()
	if jump := r.book.Check("claude").Jump; !jump.Since.Equal(closed) || len(r.told()) != 1 {
		t.Fatalf("jump %+v, the second block closed at %s", jump, closed)
	}
}

func TestWhichBlocksAreAJump(t *testing.T) {
	at := func(hour int) time.Time { return monday.Add(time.Duration(hour) * time.Hour) }
	block := func(hour int, known, usdPerPoint float64) judged {
		return judged{At: at(hour), Moved: 10, Predicted: 10 * usdPerPoint / 57, USD: 10 * usdPerPoint, Known: known}
	}
	fine, half, twice, unknown := block(9, 57, 57), block(2, 57, 28.5), block(3, 57, 114), block(4, 0, 28.5)
	outside, good, unpaid := half, half, block(5, 57, -0.0005)
	outside.Outside, unpaid.Outside, good.Predicted = true, true, 10
	halved := RateJump{FromUSD: 57, ToUSD: 28.5, Since: at(2)}
	for name, tc := range map[string]struct {
		blocks []judged
		told   time.Time
		want   RateJump
	}{
		"both halved":              {[]judged{fine, half, fine, half, fine}, time.Time{}, halved},
		"both doubled":             {[]judged{twice, twice, fine}, time.Time{}, RateJump{FromUSD: 57, ToUSD: 114, Since: at(3)}},
		"about the same":           {[]judged{block(1, 57, 20), half}, time.Time{}, RateJump{FromUSD: 57, ToUSD: 24.25, Since: at(2)}},
		"read in another order":    {[]judged{half, block(1, 57, 20)}, time.Time{}, RateJump{FromUSD: 57, ToUSD: 24.25, Since: at(2)}},
		"on different plans":       {[]judged{half, {At: at(1), Moved: 10, Predicted: 5, USD: 71.25, Known: 14.25}}, time.Time{}, RateJump{FromUSD: 35.625, ToUSD: 17.8125, Since: at(2)}},
		"one block larger":         {[]judged{half, {At: at(1), Moved: 30, Predicted: 10, USD: 600, Known: 41}}, time.Time{}, RateJump{FromUSD: 45, ToUSD: 22.125, Since: at(2)}},
		"in opposite directions":   {[]judged{half, twice}, time.Time{}, RateJump{}},
		"by different factors":     {[]judged{half, block(4, 57, 17)}, time.Time{}, RateJump{}},
		"the last used elsewhere":  {[]judged{half, half, outside}, time.Time{}, RateJump{}},
		"used there on no dollars": {[]judged{half, half, unpaid}, time.Time{}, RateJump{}},
		"the first used elsewhere": {[]judged{outside, half}, time.Time{}, RateJump{}},
		"both after use elsewhere": {[]judged{outside, half, half}, time.Time{}, halved},
		"one knew nothing yet":     {[]judged{unknown, half}, time.Time{}, RateJump{}},
		"both around such a one":   {[]judged{half, unknown, half}, time.Time{}, halved},
		"only one is news":         {[]judged{fine, half}, time.Time{}, RateJump{}},
		"both around a good one":   {[]judged{half, good, half}, time.Time{}, halved},
		"one of them good":         {[]judged{half, good}, time.Time{}, RateJump{}},
		"the latest read first":    {[]judged{block(3, 57, 28.5), block(1, 57, 11), half}, time.Time{}, RateJump{FromUSD: 57, ToUSD: 28.5, Since: at(3)}},
		"both after the told one":  {[]judged{half, half}, at(1), halved},
		"the told one":             {[]judged{half, half}, at(2), RateJump{}},
		"one block after the told": {[]judged{half, block(3, 57, 28.5)}, at(2), RateJump{}},
	} {
		got, seen := jumpOf(tc.blocks, tc.told, 1.5)
		if seen != (tc.want != RateJump{}) || !near(got.FromUSD, tc.want.FromUSD, 0.01) || !near(got.ToUSD, tc.want.ToUSD, 0.01) || !got.Since.Equal(tc.want.Since) {
			t.Errorf("%s: %+v %v", name, got, seen)
		}
	}
}

func TestACheckThatNeverPassedTellsNoJump(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	r.elevenPoints(m, 28)
	for range 3 {
		r.elevenPoints(m, r.rate(t, m)/2)
	}
	if check := r.book.Check("claude"); check.Ready || check.Blocks-check.Good < 2 || check.Jump != (RateJump{}) || len(r.told()) != 0 {
		t.Fatalf("check %+v, told %+v", check, r.told())
	}
}

func TestATimeForOneProviderLeavesTheOthersAlone(t *testing.T) {
	x, y := claude("x"), codex("y")
	r := newRig(x, y)
	r.only = "claude"
	r.poll()
	r.elevenPoints(x, 57)
	r.elevenPoints(y, 40)
	r.elevenPoints(y, 40)
	before := r.book.Check("codex")
	r.since = r.now.Add(time.Minute)
	r.poll()
	if got := r.rate(t, x); got != 28 {
		t.Errorf("claude goes on at %v", got)
	}
	if got := r.rate(t, y); !near(got, 40, 0.01) || r.book.Check("codex") != before || before.Blocks == 0 {
		t.Errorf("codex: rate %v, check %+v, before %+v", got, r.book.Check("codex"), before)
	}
}

func TestRatesOfTheVersionBeforeGoOn(t *testing.T) {
	for _, tc := range []struct {
		usd           float64
		good, outside int
	}{{570, 1, 0}, {0, 0, 1}} {
		m := claude("a")
		r := newRig(m)
		m.used = 25
		at := monday.Format(time.RFC3339)
		r.store.values["ready:claude"] = `{"v":1,"ready":true,"blocks":[{"moved":10,"predicted":30}],"windows":{"a":{"7d":{"learned":[{"at":"` + at + `","points":10,"usd":570}],` +
			`"open":{"since":"` + at + `","from_used":20,"from_usd":0,"read_at":"` + at + `","used":25,"usd":0,"resets_at":"` + m.resetsAt.Format(time.RFC3339) + `","outside":true},"seen_at":"` + at + `"}}}}`
		r.restart()
		r.poll()
		if check := r.book.Check("claude"); !check.Ready || check.Blocks != 1 || !near(r.rate(t, m), 57, 0.01) {
			t.Fatalf("rate %v, check %+v", r.rate(t, m), check)
		}
		r.use(m, tc.usd, 5)
		r.poll()
		if check := r.book.Check("claude"); check.Blocks != 2 || check.Good != tc.good || r.book.OutsideUse("a") != tc.outside {
			t.Fatalf("the block that was open, on $%v: %+v, use outside %d", tc.usd, check, r.book.OutsideUse("a"))
		}
	}
}

func TestAReadingFromBeforeTheChangeOpensNoBlock(t *testing.T) {
	known, added := claude("known"), claude("added")
	r := newRig(known)
	r.poll()
	r.since = r.now.Add(time.Minute)
	r.meters = append(r.meters, added)
	known.unread, added.unread, added.readAt = true, true, r.now
	r.poll()
	known.unread, added.unread, r.since = false, false, time.Time{}
	for _, m := range r.meters {
		m.used += 2
	}
	r.poll()
	for range 9 {
		for _, m := range r.meters {
			r.use(m, 28, 1)
		}
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 0 {
		t.Fatalf("points from before the change are in a block: %+v", check)
	}
}

func TestWhatATimeDropsStaysGoneWithTheSetting(t *testing.T) {
	for name, meters := range map[string]int{"an old reading": 1, "no reading at all": 0} {
		m := claude("a")
		r := newRig(m)
		r.poll()
		r.elevenPoints(m, 57)
		m.unread, r.meters, r.since = true, r.meters[:meters], r.now.Add(time.Hour)
		r.now = r.since
		r.poll()
		r.since = time.Time{}
		r.restart()
		if got := r.rate(t, m); got != 28 {
			t.Errorf("%s: rate %v, the drop wasn't kept", name, got)
		}
	}
}

func TestACheckThatFailsAgainAtOnceFailsSinceThen(t *testing.T) {
	a, b := claude("a"), claude("b")
	r := newRig(a, b)
	r.poll()
	for range 10 {
		r.elevenPoints(a, 57)
	}
	for r.book.Check("claude").FailingSince.IsZero() {
		r.elevenPoints(a, 15)
	}
	a.used, a.resetsAt = 0, a.resetsAt.Add(7*24*time.Hour)
	r.now = r.now.Add(2 * time.Hour)
	r.poll()
	began := r.now
	b.used, b.resetsAt = 0, a.resetsAt
	r.poll()
	r.use(a, 900, 10)
	r.use(b, 200, 10)
	r.since = began
	r.poll()
	if check := r.book.Check("claude"); check.Blocks != 2 || check.Good != 0 || !check.FailingSince.Equal(r.now) {
		t.Fatalf("at %s: %+v", r.now, check)
	}
}

func TestAProviderThatIsReadyStaysReadyWhenItsCheckStartsAgain(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.elevenPoints(m, 57)
	}
	for r.book.Check("claude").FailingSince.IsZero() {
		r.elevenPoints(m, 15)
	}
	r.since = r.now
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 0 || !check.FailingSince.IsZero() {
		t.Fatalf("before the next poll: %+v", check)
	}
	r.poll()
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 0 || !check.FailingSince.IsZero() {
		t.Fatalf("started again: %+v", check)
	}
	r.elevenPoints(m, 90)
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 1 || check.Good != 0 || !check.FailingSince.IsZero() {
		t.Fatalf("one bad block: %+v", check)
	}
	r.elevenPoints(m, 28)
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 2 || check.Good != 0 || check.FailingSince.IsZero() {
		t.Fatalf("two bad blocks, so nine of ten can't pass any more: %+v", check)
	}
	r.margin = 5
	r.poll()
	if check := r.book.Check("claude"); !check.FailingSince.IsZero() || check.Blocks != 2 {
		t.Fatalf("none of them is bad any more: %+v", check)
	}
}

func TestAProviderWithoutAStartValueSaysNothingAhead(t *testing.T) {
	m := codex("c")
	r := newRig(m)
	r.poll()
	r.elevenPoints(m, 8)
	r.since = r.now.Add(time.Hour)
	if at, usd, ahead := r.book.ChangeAhead("codex", r.now); ahead || usd != 0 || !at.IsZero() {
		t.Fatalf("ahead: %v %v", at, usd)
	}
	r.now = r.since
	if usd, known := r.book.PerPercent("c", Window7d); known {
		t.Fatalf("a rate from before the change: %v", usd)
	}
	r.poll()
	if usd, known := r.book.PerPercent("c", Window7d); known {
		t.Fatalf("a rate from before the change, a reading later: %v", usd)
	}
}

func TestCodexLoginsBorrowTooAndTheFiveHourWindowDoesNot(t *testing.T) {
	a, b, used, still := codex("a"), codex("b"), 0.0, 0.0
	a.fiveHour, b.fiveHour = &used, &still
	r := newRig(a, b)
	r.poll()
	for range 10 {
		used++
		r.use(a, 8, 1)
		r.poll()
	}
	if got := r.rate(t, b); !near(got, 8, 0.01) {
		t.Fatalf("rate = %v", got)
	}
	if _, known := r.book.PerPercent("a", Window5h); !known {
		t.Fatal("no 5-hour rate after a block")
	}
	if got, known := r.book.PerPercent("b", Window5h); known {
		t.Fatalf("a borrowed 5-hour rate: %v", got)
	}
	r.elevenPoints(b, 8)
	if check := r.book.Check("codex"); check.Blocks != 1 || check.Good != 1 {
		t.Fatalf("check = %+v", check)
	}
}

func TestAReadingFromBeforeADisabledSpellOpensNoBlock(t *testing.T) {
	for name, spell := range map[string]func(r *rig, m *meter){
		"seen by a poll": func(r *rig, m *meter) { m.disabled = true; r.poll(); m.disabled = false },
		"between two polls": func(r *rig, m *meter) {
			r.book.Switched(m.index, false, r.now.Add(time.Minute))
			r.book.Switched(m.index, true, r.now.Add(2*time.Minute))
		},
		"between two polls, then a restart": func(r *rig, m *meter) {
			r.book.Switched(m.index, false, r.now.Add(time.Minute))
			r.restart()
		},
	} {
		m := claude("a")
		r := newRig(m)
		r.poll()
		spell(r, m)
		usedDuringTheSpell := 2.0
		m.used += usedDuringTheSpell
		m.unread = true
		r.poll()
		m.unread = false
		r.poll()
		for range 9 {
			r.use(m, 15, 1)
			r.poll()
		}
		if check := r.book.Check("claude"); check.Blocks != 0 {
			t.Errorf("%s: the spell's points are in a block: %+v", name, check)
		}
	}
}

func TestASwitchWhileTheStoreDoesNotAnswerCutsTheBlockItHolds(t *testing.T) {
	for name, spell := range map[string]func(r *rig, m *meter){
		"off and on": func(r *rig, m *meter) {
			r.book.Switched(m.index, false, r.now)
			r.book.Switched(m.index, true, r.now)
		},
		"off since before the restart, then on": func(r *rig, m *meter) {
			m.disabled = true
			r.poll()
			m.disabled = false
			r.book.Switched(m.index, true, r.now)
		},
		"nothing counts for a while": func(r *rig, m *meter) { r.book.Interrupt(r.now) },
	} {
		m := claude("a")
		r := newRig(m)
		r.poll()
		for range 8 {
			r.use(m, 15, 1)
			r.poll()
		}
		r.store.err = errors.New("the store is busy")
		r.restart()
		spell(r, m)
		r.store.err = nil
		usedDuringTheSpell := 2.0
		m.used += usedDuringTheSpell
		r.poll()
		for range 9 {
			r.use(m, 15, 1)
			r.poll()
		}
		if check := r.book.Check("claude"); check.Blocks != 0 {
			t.Errorf("%s: the block went on across the spell: %+v", name, check)
		}
	}
}

func TestSwitchingOnALoginThatIsOnCutsNothing(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.use(m, 15, 1)
		r.book.Switched(m.index, true, r.now)
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 1 {
		t.Fatalf("check = %+v", check)
	}
}

func TestAStoreThatDoesNotAnswerKeepsWhatItHolds(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for range 10 {
		r.elevenPoints(m, 28)
	}
	r.store.err = errors.New("the store is busy")
	r.restart()
	r.poll()
	if check := r.book.Check("claude"); check.Ready || check.Blocks != 0 {
		t.Fatalf("while it doesn't answer: %+v", check)
	}
	r.store.err = nil
	r.poll()
	if check := r.book.Check("claude"); !check.Ready || check.Blocks != 10 {
		t.Fatalf("once it answers: %+v", check)
	}
}

func TestOldLessonsEndInThePollThatAlsoTurnsTheCheck(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for i := range 10 {
		r.elevenPoints(m, 30+float64(i))
	}
	if !r.book.Check("claude").Ready {
		t.Fatal("not ready")
	}
	r.margin, r.now = 1, r.now.Add(learnFor+time.Hour)
	r.poll()
	if check := r.book.Check("claude"); check.FailingSince.IsZero() || !near(r.rate(t, m), 38.5, 0.5) {
		t.Fatalf("rate %v, check %+v", r.rate(t, m), check)
	}
}

func TestACutBlockNeitherTeachesNorCounts(t *testing.T) {
	for name, cut := range map[string]func(r *rig, m *meter){
		"scheduled reset":                 func(r *rig, m *meter) { m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour) },
		"reset that already reads higher": func(r *rig, m *meter) { m.used, m.resetsAt = 40, m.resetsAt.Add(7*24*time.Hour) },
		"early refill":                    func(r *rig, m *meter) { m.used = 0 },
		"early refill the level hides":    func(r *rig, m *meter) { m.refilledAt = r.now.Add(poll) },
		"disabled until a poll":           func(r *rig, m *meter) { m.disabled = true; r.poll(); m.disabled = false },
		"disabled between two polls": func(r *rig, m *meter) {
			r.book.Switched(m.index, false, r.now)
			r.book.Switched(m.index, true, r.now)
		},
		"nothing counts for a while": func(r *rig, m *meter) { r.book.Interrupt(r.now) },
		"other prices":               func(r *rig, m *meter) { r.prices = "other" },
		"unread for over an hour": func(r *rig, m *meter) {
			m.unread = true
			for range 13 {
				r.poll()
			}
			m.unread = false
		},
		"the ledger is lost": func(r *rig, m *meter) { r.ledger.hours = map[string]map[int64]float64{} },
	} {
		t.Run(name, func(t *testing.T) {
			m := claude("a")
			r := newRig(m)
			r.poll()
			for range 18 {
				r.use(m, 30, 0.5)
				r.poll()
			}
			cut(r, m)
			r.poll()
			for range 18 {
				r.use(m, 30, 0.5)
				r.poll()
			}
			if check := r.book.Check("claude"); check.Blocks != 0 || r.rate(t, m) != 28 {
				t.Fatalf("rate %v, check %+v", r.rate(t, m), check)
			}
			for range 2 {
				r.use(m, 30, 0.5)
				r.poll()
			}
			if check := r.book.Check("claude"); check.Blocks != 1 || !near(r.rate(t, m), 60, 0.01) {
				t.Fatalf("the next block: rate %v, check %+v", r.rate(t, m), check)
			}
		})
	}
}

func TestReadingsOlderThanTheLedgerTeachNothing(t *testing.T) {
	r := newRig()
	ledger := r.ledger
	ledger.book("a", 100, monday)
	for i := range 20 {
		r.book.Observe([]LoginLevels{{
			AuthID: "a", Index: "a", Provider: "claude", ReadAt: monday.Add(time.Duration(i) * poll),
			Levels: []Level{{Window: Window7d, Used: float64(5 * i)}},
		}}, ledger, monday.Add(time.Duration(i)*poll+11*time.Minute))
	}
	if check := r.book.Check("claude"); check.Blocks != 0 {
		t.Fatalf("check = %+v", check)
	}
}

func TestRecountsAndRoundingMoveNothing(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	m.used = 50
	r.poll()
	random := rand.New(rand.NewSource(1))
	for range 500 {
		m.used = 50 + 2*random.Float64()
		r.poll()
	}
	if check := r.book.Check("claude"); check.Blocks != 0 {
		t.Fatalf("a meter that stands still made blocks: %+v", check)
	}
}

func TestFiveHourWindowLearnsApartAndIsNotChecked(t *testing.T) {
	m, used := claude("a"), 0.0
	m.fiveHour = &used
	r := newRig(m)
	r.poll()
	if _, known := r.book.PerPercent("a", Window5h); known {
		t.Fatal("a 5-hour rate before its first block")
	}
	for range 10 {
		used++
		r.use(m, 2, 0.1)
		r.poll()
	}
	if got, known := r.book.PerPercent("a", Window5h); !known || !near(got, 2, 0.01) {
		t.Fatalf("rate = %v %v", got, known)
	}
	if check := r.book.Check("claude"); check.Blocks != 0 {
		t.Fatalf("check = %+v", check)
	}
}

func TestMarginFollowsTheConfig(t *testing.T) {
	m := claude("a")
	r := newRig(m)
	r.poll()
	for i := range 10 {
		r.elevenPoints(m, []float64{25, 9}[i%2])
	}
	check := r.book.Check("claude")
	if check.Ready || check.MarginThatPasses <= 1.5 {
		t.Fatalf("check = %+v", check)
	}
	r.margin = check.MarginThatPasses
	r.poll()
	if check = r.book.Check("claude"); !check.Ready || check.Good < 9 {
		t.Fatalf("at the margin that passes = %+v", check)
	}
	r.margin = math.NaN()
	if check = r.book.Check("claude"); check.Margin != defaultMargin {
		t.Fatalf("margin = %v", check.Margin)
	}
}

func TestUnreadableOrOtherVersionsRatesStartOver(t *testing.T) {
	for _, kept := range []string{`{"v":1,"windows":[]}`, `not json`, `null`, `{"v":99,"ready":true}`} {
		r := newRig(claude("a"))
		r.store.values["ready:claude"] = kept
		r.restart()
		r.poll()
		if check := r.book.Check("claude"); check.Ready || check.Blocks != 0 || r.rate(t, r.meters[0]) != 28 {
			t.Errorf("from %s: %+v", kept, check)
		}
	}
}

func TestRandomHonestWeeksPassAndRatesStayNearTheTruth(t *testing.T) {
	for seed := range int64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			meters, truth := []*meter{}, []float64{}
			for i := range 4 {
				meters = append(meters, claude(fmt.Sprint("login-", i)))
				truth = append(truth, 24+12*random.Float64())
			}
			r := newRig(meters...)
			r.poll()
			for range 3 * 24 * 12 {
				for i, m := range meters {
					if m.used >= 99 {
						m.used, m.resetsAt = 0, m.resetsAt.Add(7*24*time.Hour)
						continue
					}
					points := random.ExpFloat64() * 0.3
					r.use(m, points*truth[i]*(0.7+0.6*random.Float64()), points)
				}
				r.poll()
			}
			if check := r.book.Check("claude"); !check.Ready || check.Good < 9 {
				t.Errorf("check = %+v", check)
			}
			for i, m := range meters {
				if got := r.rate(t, m); !near(got/truth[i], 1, 0.15) {
					t.Errorf("rate %v, truth %v", got, truth[i])
				}
			}
		})
	}
}
