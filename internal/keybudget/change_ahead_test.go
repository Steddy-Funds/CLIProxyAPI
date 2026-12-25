package keybudget

import (
	"cmp"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

const (
	usdBefore, usdAfterwards = 57.0, 28.0
	simulatedStep            = 5 * time.Minute
	greedyUSDPerStep         = 20
)

type belief func(now time.Time) (usdPerPercent float64, announced rateChange)

type simulatedWeek struct {
	start, until time.Time
	logins       []gateLogin
	usdPerDay    float64
	usdPerWeek   float64
	usesFrom     time.Time
	hasAGreedy   bool

	meterDoublesAt time.Time
	believed       belief

	learnsOnTheRealBook bool
	showsWholePercents  bool
}

type simulatedHour struct {
	at       time.Time
	swarmUSD float64
}

type simulatedResult struct {
	hours         []simulatedHour
	shortByDay    map[string]float64
	emptyWhenOwed []time.Time

	biggestHoldJump, biggestPaceJump     float64
	biggestHoldJumpAt, biggestPaceJumpAt time.Time
}

func (s simulatedWeek) usdPerPercent(now time.Time) float64 {
	if now.Before(s.meterDoublesAt) {
		return usdBefore
	}
	return usdAfterwards
}

func (s simulatedWeek) serve(bench *gateBench, logins []gateLogin, key string, usd float64, now time.Time) bool {
	view, denied := bench.gate.Admit(key, "made-up", []string{"claude"}, now)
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
	logins[chosen].used = min(100, logins[chosen].used+usd/s.usdPerPercent(now))
	bench.ledger.spend(key, "claude", usd, now)
	if bench.learning != nil {
		bench.learning.ledger.book(logins[chosen].index(), usd, now)
	}
	return true
}

func (s simulatedWeek) shown(logins []gateLogin) []gateLogin {
	shown := slices.Clone(logins)
	for i := range shown {
		if s.showsWholePercents {
			shown[i].used = math.Floor(shown[i].used)
		}
	}
	return shown
}

func (s simulatedWeek) run() simulatedResult {
	const callUSD = 0.5
	bench := newGateBench(gateKey("prod", "free", "claude", s.usdPerDay, s.usdPerWeek), gateKey("swarm", "limited"), gateKey("greedy", "free"))
	bench.ledger.recent["swarm"] = callUSD
	logins := slices.Clone(s.logins)
	if s.learnsOnTheRealBook {
		bench.learnOnTheRealBook(s.meterDoublesAt, s.start, logins...)
	}
	result := simulatedResult{shortByDay: map[string]float64{}}
	used := 0.0
	heldBefore, paceBefore, hour := math.NaN(), math.NaN(), simulatedHour{at: s.start}
	for now := s.start; now.Before(s.until); now = now.Add(simulatedStep) {
		wasReset := false
		for i := range logins {
			if !logins[i].resets.After(now) {
				logins[i].used, logins[i].resets, wasReset = 0, logins[i].resets.Add(week), true
			}
		}
		if s.learnsOnTheRealBook {
			bench.learning.now = now
		} else {
			usd, announced := s.believed(now)
			for i := range logins {
				logins[i].rate = usd
			}
			bench.rates.changes["claude"] = announced
		}
		bench.read(now, s.shown(logins)...)

		book := bench.gate.read("claude", now)
		held := 0.0
		for _, login := range book.logins {
			held += login.week.heldAll()
			if login.week.emptyWhileOwedAbove(len(login.week.unmet)) {
				result.emptyWhenOwed = append(result.emptyWhenOwed, now)
			}
		}
		if jump := math.Abs(held - heldBefore); !wasReset && jump > result.biggestHoldJump {
			result.biggestHoldJump, result.biggestHoldJumpAt = jump, now
		}
		if jump := math.Abs(book.pace.usdPerHour/paceBefore - 1); !wasReset && jump > result.biggestPaceJump {
			result.biggestPaceJump, result.biggestPaceJumpAt = jump, now
		}
		heldBefore, paceBefore = held, book.pace.usdPerHour
		if s.learnsOnTheRealBook {
			bench.learning.observe(s.shown(logins)...)
		}

		today := now.In(bench.gate.policy.zone).Format(time.DateOnly)
		due := s.usdPerDay * simulatedStep.Hours() / 24
		if s.usdPerWeek > 0 {
			due = min(due, s.usdPerWeek-used)
		}
		if due > crumbUSD && !now.Before(s.usesFrom) {
			if s.serve(bench, logins, "prod", due, now) {
				used += due
			} else {
				result.shortByDay[today] += due
			}
		}
		for usd := 0.0; s.hasAGreedy && usd < greedyUSDPerStep && s.serve(bench, logins, "greedy", callUSD, now); usd += callUSD {
		}
		for s.serve(bench, logins, "swarm", callUSD, now) {
			hour.swarmUSD += callUSD
			bench.gate.write("claude", now)
		}
		if next := now.Add(simulatedStep); next.Sub(hour.at) >= time.Hour {
			result.hours = append(result.hours, hour)
			hour = simulatedHour{at: next}
		}
	}
	return result
}

func (r simulatedResult) swarmUSD(from, until time.Time) (usd float64) {
	for _, hour := range r.hours {
		if !hour.at.Before(from) && hour.at.Before(until) {
			usd += hour.swarmUSD
		}
	}
	return usd
}

func (r simulatedResult) swarmAroundTheChange(change time.Time) (afterPerBefore float64) {
	const aBurstAndTheHourItEndsIn = 13 * time.Hour
	return r.swarmUSD(change, change.Add(aBurstAndTheHourItEndsIn)) / r.swarmUSD(change.Add(-aBurstAndTheHourItEndsIn), change)
}

func (r simulatedResult) keepsWhatIsOwed(t *testing.T) {
	t.Helper()
	if len(r.shortByDay) > 0 || len(r.emptyWhenOwed) > 0 {
		t.Errorf("short %v, empty while owed at %v", r.shortByDay, r.emptyWhenOwed)
	}
}

func (r simulatedResult) passesEvenly(t *testing.T, change time.Time) {
	t.Helper()
	r.keepsWhatIsOwed(t)
	if r.biggestHoldJump > 0.1 {
		t.Errorf("the hold jumps by %v%% at %v", r.biggestHoldJump, r.biggestHoldJumpAt)
	}
	if r.biggestPaceJump > 0.2 {
		t.Errorf("the pace jumps by %v at %v", r.biggestPaceJump, r.biggestPaceJumpAt)
	}
	if after := r.swarmAroundTheChange(change); math.Abs(after-1) > 0.25 {
		t.Errorf("after the change the swarm gets %v times what it got before", after)
	}
}

func knownAhead(change, until time.Time) belief {
	return func(now time.Time) (float64, rateChange) {
		if now.Before(until) {
			return usdBefore, rateChange{change, usdAfterwards}
		}
		return usdAfterwards, rateChange{}
	}
}

func knownOnceItIsThere(change time.Time) belief {
	return func(now time.Time) (float64, rateChange) {
		if now.Before(change) {
			return usdBefore, rateChange{}
		}
		return usdAfterwards, rateChange{}
	}
}

func theWeekOfTheChange(t *testing.T) (change time.Time, weeks map[string]simulatedWeek) {
	change = atUTC(t, "2027-01-04T00:00:00Z")
	fiveLogins := []gateLogin{
		{id: "far", provider: "claude", used: 63, resets: atUTC(t, "2027-01-07T15:00:00Z")},
		{id: "second", provider: "claude", used: 57, resets: atUTC(t, "2027-01-07T13:00:00Z")},
		{id: "third", provider: "claude", used: 56, resets: atUTC(t, "2027-01-07T13:00:00Z")},
		{id: "empty", provider: "claude", used: 100, resets: atUTC(t, "2027-01-01T09:00:00Z")},
		{id: "almost", provider: "claude", used: 99, resets: atUTC(t, "2027-01-05T08:00:00Z")},
	}
	oneLogin := []gateLogin{{id: "only", provider: "claude", used: 10, resets: atUTC(t, "2027-01-07T15:00:00Z")}}
	start := atUTC(t, "2027-01-01T05:00:00Z")
	week := simulatedWeek{start: start, until: start.Add(week + 12*time.Hour), meterDoublesAt: change}
	with := func(logins []gateLogin, perDay, perWeek float64, from time.Time) simulatedWeek {
		w := week
		w.logins, w.usdPerDay, w.usdPerWeek, w.usesFrom = logins, perDay, perWeek, from
		return w
	}
	return change, map[string]simulatedWeek{
		"five logins":                           with(fiveLogins, 30, 150, start),
		"five logins and a large guarantee":     with(fiveLogins, 250, 0, start),
		"one login":                             with(oneLogin, 30, 150, start),
		"one login and a large guarantee":       with(oneLogin, 250, 0, start),
		"five logins, first used at the change": with(fiveLogins, 100, 100, change),
		"one login, first used at the change":   with(oneLogin, 100, 100, change),
	}
}

func TestAWeekInWhichAPercentLosesHalfItsWorth(t *testing.T) {
	change, weeks := theWeekOfTheChange(t)
	for name, week := range weeks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			week.believed = knownOnceItIsThere(change)
			surprised := week.run()
			week.believed = knownAhead(change, change)
			prepared := week.run()
			t.Logf("known ahead: biggest step of the hold %.2f%%, swarm after/before %.2f, short %v; known once it's there: %.2f%% at %v, %.2f, short %v",
				prepared.biggestHoldJump, prepared.swarmAroundTheChange(change), prepared.shortByDay,
				surprised.biggestHoldJump, surprised.biggestHoldJumpAt, surprised.swarmAroundTheChange(change), surprised.shortByDay)
			prepared.passesEvenly(t, change)
			if !surprised.biggestHoldJumpAt.Equal(change) || surprised.swarmAroundTheChange(change) > 0.7 {
				t.Errorf("without knowing ahead nothing goes wrong, so this week shows nothing: %+v", surprised)
			}
		})
	}
}

func TestAKeyWithoutAPaceLeavesWhatIsOwedAfterTheChange(t *testing.T) {
	change, weeks := theWeekOfTheChange(t)
	for name, guarantee := range map[string]struct{ perDay, perWeek float64 }{
		"$30 a day, $150 a week": {30, 150}, "$400 a day, $400 a week": {400, 400}, "$200 a day, $600 a week": {200, 600}, "$250 a day": {250, 0}, "$400 a day, $1000 a week": {400, 1000},
	} {
		for when, from := range map[string]time.Time{"from the start": {}, "from its day on": change.Add(-19 * time.Hour), "from the change on": change} {
			t.Run(name+", used "+when, func(t *testing.T) {
				t.Parallel()
				week := weeks["one login"]
				week.believed, week.hasAGreedy = knownAhead(change, change), true
				week.until = week.logins[0].resets.Add(-cushionFades)
				week.usdPerDay, week.usdPerWeek, week.usesFrom = guarantee.perDay, guarantee.perWeek, from
				if result := week.run(); len(result.shortByDay) > 0 {
					t.Errorf("short %v", result.shortByDay)
				}
			})
		}
	}
}

func TestALoginThatResetsSoonAfterTheChangeKeepsWhatIsOwed(t *testing.T) {
	change, weeks := theWeekOfTheChange(t)
	for _, name := range []string{"one login", "one login and a large guarantee", "one login, first used at the change"} {
		for _, soon := range []time.Duration{10 * time.Minute, 6 * time.Hour, 30 * time.Hour} {
			t.Run(name+", "+soon.String(), func(t *testing.T) {
				t.Parallel()
				week := weeks[name]
				week.believed = knownAhead(change, change)
				week.logins = []gateLogin{{id: "only", provider: "claude", used: 63, resets: change.Add(soon)}}
				if result := week.run(); len(result.shortByDay) > 0 || len(result.emptyWhenOwed) > 0 {
					t.Errorf("short %v, empty while owed at %v", result.shortByDay, result.emptyWhenOwed)
				}
			})
		}
	}
}

func TestAnAnnouncedChangeThatMovesInTheMiddleOfTheWeek(t *testing.T) {
	change, weeks := theWeekOfTheChange(t)
	early := change.Add(-36 * time.Hour)
	for name, week := range weeks {
		if week.usesFrom.Equal(change) {
			continue
		}
		for way, moved := range map[string]func(*simulatedWeek){
			"it comes early": func(w *simulatedWeek) { w.meterDoublesAt, w.believed = early, knownAhead(change, early) },
			"it is called off": func(w *simulatedWeek) {
				w.meterDoublesAt = w.until
				w.believed = func(now time.Time) (float64, rateChange) {
					if now.Before(early) {
						return usdBefore, rateChange{change, usdAfterwards}
					}
					return usdBefore, rateChange{}
				}
			},
			"it is put off by a day": func(w *simulatedWeek) {
				later := change.Add(24 * time.Hour)
				w.meterDoublesAt = later
				w.believed = func(now time.Time) (float64, rateChange) {
					if now.Before(early) {
						return usdBefore, rateChange{change, usdAfterwards}
					}
					return knownAhead(later, later)(now)
				}
			},
		} {
			t.Run(name+", "+way, func(t *testing.T) {
				t.Parallel()
				week := week
				moved(&week)
				result := week.run()
				t.Logf("biggest step of the hold %.2f%% at %v", result.biggestHoldJump, result.biggestHoldJumpAt)
				if len(result.shortByDay) > 0 || len(result.emptyWhenOwed) > 0 {
					t.Errorf("short %v, empty while owed at %v", result.shortByDay, result.emptyWhenOwed)
				}
				if isAStep := result.biggestHoldJump > 0.1; isAStep && !result.biggestHoldJumpAt.Equal(early) {
					t.Errorf("the hold jumps by %v%% at %v, not when the date moved", result.biggestHoldJump, result.biggestHoldJumpAt)
				}
			})
		}
	}
}

func TestAChangeNobodyKnowsOf(t *testing.T) {
	_, weeks := theWeekOfTheChange(t)
	for name, isKept := range map[string]bool{
		"five logins": true, "five logins and a large guarantee": true, "one login": true, "one login and a large guarantee": false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			week := weeks[name]
			week.believed = func(time.Time) (float64, rateChange) { return usdBefore, rateChange{} }
			result := week.run()
			t.Logf("short %v", result.shortByDay)
			if kept := len(result.shortByDay) == 0; kept != isKept {
				t.Errorf("guarantee kept: %t, short %v", kept, result.shortByDay)
			}
		})
	}
}

func beforeAChange(t *testing.T, before time.Duration, login gateLogin) (bench *gateBench, now, change time.Time) {
	change = atUTC(t, "2027-01-04T00:00:00Z")
	now = change.Add(-before)
	bench = newGateBench(gateKey("prod", "free", "claude", 24.0, 0.0), gateKey("swarm", "limited"))
	bench.rates.changes["claude"] = rateChange{change, usdAfterwards}
	login.id, login.provider, login.rate = "a", "claude", cmp.Or(login.rate, usdBefore)
	bench.read(now, login)
	return bench, now, change
}

func TestTheHoldAndThePaceAcrossAChange(t *testing.T) {
	const beforeItsDay, untilTheReset = 48.0, 67.0 + 48
	reset := atUTC(t, "2027-01-06T00:00:00Z")
	bench, now, _ := beforeAChange(t, 48*time.Hour, gateLogin{used: 20, resets: reset})
	held := 1.5 * (beforeItsDay/usdBefore + (untilTheReset-beforeItsDay)/usdAfterwards)
	if got := bench.heldOn("a", now); !near2(got, held, 1e-9) {
		t.Errorf("held %v%%, want %v%%", got, held)
	}
	pace := (80 - held - 2) / (48/usdBefore + 48/usdAfterwards)
	if got := bench.gate.Pot("claude", now).PaceUSDPerHour; !near2(got, pace, 1e-9) {
		t.Errorf("pace %v, want %v", got, pace)
	}
	status := Status{Keys: []KeyStatus{{Key: "prod"}}, Providers: []ProviderStatus{{Provider: "claude"}}}
	bench.gate.Describe(&status, now)
	if shown := status.Keys[0].Guarantee["claude"].HeldUSD; !near2(shown, 1.5*untilTheReset, 1e-9) {
		t.Errorf("shown as $%v held", shown)
	}
}

func TestALoginThatWouldGainWorthStaysAtItsWorthNow(t *testing.T) {
	const onASmallerPlan, share, untilTheReset, untilTheResetHours, leftToday = 7.0, 0.1, 24.0 * 3, 72, 24.0
	change := atUTC(t, "2027-01-04T00:00:00Z")
	bench, now, _ := beforeAChange(t, 19*time.Hour, gateLogin{
		rate: onASmallerPlan, used: 20, resets: atUTC(t, "2027-01-06T05:00:00Z"), fiveUsed: 10, fiveResets: change.Add(time.Hour), fiveRate: onASmallerPlan * share,
	})
	pace := bench.gate.Pot("claude", now).PaceUSDPerHour
	if want := (80 - 1.5*untilTheReset/onASmallerPlan - 2) * onASmallerPlan / untilTheResetHours; !near2(pace, want, 1e-9) {
		t.Errorf("pace %v, want %v", pace, want)
	}
	login := bench.gate.read("claude", now).logins[0]
	if got, want := login.week.heldAll(), 1.5*untilTheReset/onASmallerPlan; !near2(got, want, 1e-9) {
		t.Errorf("held %v%% of the week, want %v%%", got, want)
	}
	if got, want := login.short.heldAll(), 1.5*leftToday/onASmallerPlan/share; !near2(got, want, 1e-9) {
		t.Errorf("held %v%% of the five hours, want %v%%", got, want)
	}
}

func TestTheFiveHoursAcrossAChange(t *testing.T) {
	const aDay, share = 24.0, 0.1
	for _, usedToday := range []float64{0, 10} {
		change := atUTC(t, "2027-01-04T00:00:00Z")
		bench, now, _ := beforeAChange(t, time.Hour, gateLogin{
			used: 20, resets: change.Add(48 * time.Hour), fiveUsed: 10, fiveResets: change.Add(3 * time.Hour), fiveRate: usdBefore * share,
		})
		bench.ledger.spend("prod", "claude", usedToday, now)
		want := 1.5 * (aDay - usedToday) / usdAfterwards / share
		if got := bench.gate.read("claude", now).logins[0].short.heldAll(); !near2(got, want, 1e-9) {
			t.Errorf("$%v used today: held %v%% of the five hours, want %v%%", usedToday, got, want)
		}
	}
}

func TestWhenALoginOpensAgainIsForeseenAtTheWorthItHasThen(t *testing.T) {
	change := atUTC(t, "2027-01-04T00:00:00Z")
	reset := change.Add(24 * time.Hour)
	bench, now, _ := beforeAChange(t, time.Hour, gateLogin{used: 96.5, resets: reset, fiveUsed: 100, fiveResets: change.Add(2 * time.Hour)})
	if got := bench.gate.read("claude", now).servableAt; !got.Equal(reset) {
		t.Errorf("opens at %v, want %v", got, reset)
	}
	bench.rates.changes = nil
	bench.gate.SetLevels(nil)
	bench.read(now, gateLogin{id: "a", provider: "claude", rate: usdBefore, used: 96.5, resets: reset, fiveUsed: 100, fiveResets: change.Add(2 * time.Hour)})
	if got := bench.gate.read("claude", now).servableAt; !got.Equal(change.Add(2 * time.Hour)) {
		t.Errorf("without a change it opens at %v", got)
	}
}

func TestAChangeAfterEveryResetIsNoChange(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for seed := range 2_000 {
		_, bench := randomRule(t, rand.New(rand.NewPCG(uint64(seed), 7)), zone)
		levels := bench.gate.levels
		now := levels[0].ReadAt
		bench.rates.changes = map[string]rateChange{}
		without := bench.gate.compute(bench.gate.policy, levels, bench.rates, "claude", now)
		last := now
		for _, login := range without.logins {
			if login.week.resetsAt.After(last) {
				last = login.week.resetsAt
			}
		}
		for _, change := range []time.Time{last, last.Add(week)} {
			bench.rates.changes["claude"] = rateChange{change, 1}
			with := bench.gate.compute(bench.gate.policy, levels, bench.rates, "claude", now)
			isForecastOff := change.After(last) && !with.servableAt.Equal(without.servableAt)
			if isForecastOff || with.pace != without.pace || !reflect.DeepEqual(with.logins, without.logins) {
				t.Fatalf("case %d, a change at %v:\n%+v\n%+v", seed, change, with, without)
			}
		}
	}
}
