package keybudget

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type plainLogin struct {
	left, dollarsPerPercent float64
	hoursToReset            int
	free                    bool
	kept                    []float64
	owedBy                  []bool
}

type plainRule struct {
	now        time.Time
	place      *time.Location
	keys       []config.KeyBudgetKey
	uses       []gateUse
	logins     []plainLogin
	potIsOpen  bool
	potUSD     float64
	spareOpen  bool
	limitsOn   bool
	extra      float64
	guaranteed []int

	hoursToChange         int
	dollarsPerPercentThen float64
}

func (r *plainRule) promised(key int) (daily, weekly float64) {
	g := r.keys[key].Guarantee["claude"]
	if g.USDPerDay == 0 {
		return g.USDPerWeek / 7, g.USDPerWeek
	}
	return g.USDPerDay, g.USDPerWeek
}

func (r *plainRule) usedBy(key int, sinceHoursAgo float64) (usd float64) {
	for _, use := range r.uses {
		if use.key == r.keys[key].Name && r.now.Sub(use.at).Hours() <= sinceHoursAgo {
			usd += use.usd
		}
	}
	return usd
}

func (r *plainRule) usedToday(key int) (usd float64) {
	for _, use := range r.uses {
		if use.key == r.keys[key].Name && use.at.In(r.place).YearDay() == r.now.In(r.place).YearDay() {
			usd += use.usd
		}
	}
	return usd
}

func (r *plainRule) lengthOfToday() (hours float64) {
	for hour := -30; hour < 30; hour++ {
		if r.now.Add(time.Duration(hour)*time.Hour).In(r.place).YearDay() == r.now.In(r.place).YearDay() {
			hours++
		}
	}
	return hours
}

func (r *plainRule) nothingIsFree() (nothing, owed bool) {
	for _, login := range r.logins {
		keptOnIt := 0.0
		for i, kept := range login.kept {
			keptOnIt += kept
			owed = owed || kept > 0 || login.owedBy[i]
		}
		if keptOnIt > 0 {
			keptOnIt += 2 * min(1, float64(login.hoursToReset)/24)
		}
		if login.free || login.left-keptOnIt > 0 {
			return false, false
		}
	}
	return true, owed
}

func (r *plainRule) walkTheHours(dayOfHour []int, hoursInDay map[int]int, key, hours int) float64 {
	daily, weekly := r.promised(key)
	today := dayOfHour[0]
	needed := 0.0
	leftOfToday := max(0, daily-r.usedToday(key))
	if hours < hoursInDay[today] {
		leftOfToday = min(leftOfToday, daily*float64(hours)/r.lengthOfToday())
	}
	for hour := range hours {
		if day := dayOfHour[hour]; day == today {
			needed += leftOfToday / float64(min(hours, hoursInDay[day]))
		} else {
			needed += daily / float64(hoursInDay[day])
		}
	}
	if weekly > 0 {
		needed = min(needed, max(0, weekly-r.usedBy(key, float64(7*24-hours))))
	}
	return needed
}

func (r *plainRule) stillOwedAtTheChange(dayOfHour []int, hoursInDay map[int]int, key, hoursToReset int) (usd float64) {
	daily, _ := r.promised(key)
	thatDay := dayOfHour[r.hoursToChange]
	usd, hoursOfThatDay := daily, float64(hoursInDay[thatDay])
	if thatDay == dayOfHour[0] {
		usd, hoursOfThatDay = max(0, daily-r.usedToday(key)), r.lengthOfToday()
	}
	if dayOfHour[hoursToReset] == thatDay {
		return min(usd, daily*float64(hoursToReset-r.hoursToChange)/hoursOfThatDay)
	}
	for _, day := range dayOfHour[r.hoursToChange:hoursToReset] {
		if day != thatDay {
			usd += daily / float64(hoursInDay[day])
		}
	}
	return usd
}

func (r *plainRule) keepBack(margin float64) {
	const farEnough = 9 * 24
	dayOfHour, hoursInDay := make([]int, farEnough), map[int]int{}
	for hour := range dayOfHour {
		dayOfHour[hour] = r.now.Add(time.Duration(hour) * time.Hour).In(r.place).YearDay()
		hoursInDay[dayOfHour[hour]]++
	}
	r.guaranteed = nil
	for i, key := range r.keys {
		if len(key.Guarantee) > 0 && key.Mode != config.KeyBudgetModeSpare {
			r.guaranteed = append(r.guaranteed, i)
		}
	}
	var farthestFirst []int
	for _, free := range []bool{false, true} {
		var some []int
		for i := range r.logins {
			if r.logins[i].free == free {
				some = append(some, i)
			}
		}
		slices.SortStableFunc(some, func(a, b int) int { return r.logins[b].hoursToReset - r.logins[a].hoursToReset })
		farthestFirst = append(farthestFirst, some...)
	}
	for _, key := range r.guaranteed {
		missing := math.NaN()
		for _, i := range farthestFirst {
			login := &r.logins[i]
			untilItResets := r.walkTheHours(dayOfHour, hoursInDay, key, login.hoursToReset)
			neededThen := 0.0
			if r.hoursToChange > 0 && r.hoursToChange < login.hoursToReset && r.dollarsPerPercentThen < login.dollarsPerPercent {
				neededThen = r.stillOwedAtTheChange(dayOfHour, hoursInDay, key, login.hoursToReset)
			}
			if math.IsNaN(missing) {
				missing = untilItResets
			}
			room := login.left
			for _, kept := range login.kept {
				room -= kept
			}
			neededHere := min(missing, untilItResets)
			if lessThanATokenCosts := 1e-6; neededHere < lessThanATokenCosts {
				neededHere = 0
			}
			percentThen := 0.0
			if neededThen = min(neededHere, neededThen); neededThen > 0 {
				percentThen = min(neededThen*margin/r.dollarsPerPercentThen, max(0, room))
			}
			percent := min((neededHere-neededThen)*margin/login.dollarsPerPercent, max(0, room-percentThen))
			login.kept = append(login.kept, percent+percentThen)
			login.owedBy = append(login.owedBy, neededHere > 0)
			missing -= percent*login.dollarsPerPercent/margin + percentThen*r.dollarsPerPercentThen/margin
		}
	}
}

func (r *plainRule) stopsAt(login plainLogin, key int) (percent float64) {
	rank := slices.Index(r.guaranteed, key)
	everything := 0.0
	for i, kept := range login.kept {
		if rank < 0 || i < rank {
			percent += kept
		}
		everything += kept
	}
	if rank < 0 && everything > 0 {
		percent += 2 * min(1, float64(login.hoursToReset)/24)
	}
	return percent
}

func (r *plainRule) mayNotUse(login plainLogin, key int) bool {
	stop, rank := r.stopsAt(login, key), slices.Index(r.guaranteed, key)
	if rank < 0 {
		rank = len(r.guaranteed)
	}
	return stop > 0 && login.left <= stop || login.left <= 0 && slices.Contains(login.owedBy[:rank], true)
}

func (r *plainRule) someLoginIsOpenToAll() (open, tooCloseToTell bool) {
	const nobody = -1
	for _, login := range r.logins {
		stop := r.stopsAt(login, nobody)
		tooCloseToTell = tooCloseToTell || stop > 0 && math.Abs(login.left-stop) < 1e-6
		open = open || login.left > 0 && !r.mayNotUse(login, nobody)
	}
	return open, tooCloseToTell
}

func (r *plainRule) refusedOutright(key int) string {
	daily, weekly := r.promised(key)
	insideItsGuarantee := slices.Contains(r.guaranteed, key) && r.usedToday(key) < daily &&
		(weekly == 0 || r.usedBy(key, 7*24) < weekly)
	switch {
	case key == 0:
		return ""
	case r.keys[key].Mode == config.KeyBudgetModeSpare && !r.spareOpen:
		return "spare"
	case r.keys[key].Mode != config.KeyBudgetModeLimited || !r.limitsOn || insideItsGuarantee:
		return ""
	case r.potIsOpen && r.potUSD > 0 || r.extra > 0:
		return ""
	}
	if nothing, owed := r.nothingIsFree(); nothing && owed {
		return "hold"
	}
	return "pace"
}

func pick[T any](rng *rand.Rand, from ...T) T { return from[rng.IntN(len(from))] }

func randomRule(t *testing.T, rng *rand.Rand, zone *time.Location) (*plainRule, *gateBench) {
	now := time.Date(2026, pick(rng, time.March, time.July, time.October, time.December), 1+rng.IntN(28), rng.IntN(24), 0, 0, 0, time.UTC)
	rule := &plainRule{now: now, place: zone, limitsOn: rng.IntN(4) > 0, spareOpen: rng.IntN(2) == 0}
	names := []string{"prod", "me", "team", "swarm", "pods", "long"}
	for i, name := range names[:1+rng.IntN(len(names))] {
		mode := pick(rng, "free", "limited", "nitro", "spare", "limited")
		if i == 0 {
			mode = pick(rng, "free", "nitro")
		}
		key := config.KeyBudgetKey{Name: name, Mode: mode}
		if mode != "spare" && rng.IntN(2) == 0 {
			g := config.KeyBudgetGuarantee{USDPerDay: float64(rng.IntN(60)), USDPerWeek: float64(rng.IntN(3) * rng.IntN(200))}
			if g.USDPerDay > 0 || g.USDPerWeek > 0 {
				key.Guarantee = map[string]config.KeyBudgetGuarantee{"claude": g}
			}
		}
		rule.keys = append(rule.keys, key)
	}
	bench := newGateBench(rule.keys...)
	for range rng.IntN(8) {
		ago := time.Duration(1+rng.IntN(7*24-1)) * time.Hour
		if rng.IntN(2) == 0 {
			ago = time.Duration(1+rng.IntN(12)) * time.Hour
		}
		use := gateUse{key: pick(rng, rule.keys...).Name, provider: "claude", at: now.Add(-ago), usd: rng.Float64() * 60}
		rule.uses = append(rule.uses, use)
	}
	bench.ledger.uses = rule.uses
	var logins []gateLogin
	for i := range 1 + rng.IntN(5) {
		login := plainLogin{
			left: pick(rng, 0, 1, rng.Float64()*8, rng.Float64()*100, rng.Float64()*100, 100), dollarsPerPercent: 2 + rng.Float64()*25,
			hoursToReset: 1 + rng.IntN(7*24), free: rng.IntN(4) == 0,
		}
		if rng.IntN(5) == 0 {
			login.hoursToReset = 1 + rng.IntN(30)
		}
		rule.logins = append(rule.logins, login)
		free := 0
		if login.free {
			free = 1
		}
		logins = append(logins, gateLogin{
			id: string(rune('a' + i)), provider: "claude", used: 100 - login.left, free: free,
			resets: now.Add(time.Duration(login.hoursToReset) * time.Hour), rate: login.dollarsPerPercent,
		})
	}
	if rng.IntN(2) == 0 {
		rule.hoursToChange, rule.dollarsPerPercentThen = 1+rng.IntN(8*24), 2+rng.Float64()*25
		bench.rates.changes["claude"] = rateChange{now.Add(time.Duration(rule.hoursToChange) * time.Hour), rule.dollarsPerPercentThen}
	}
	bench.read(now, logins...)
	rule.keepBack(bench.block.HoldMargin)
	bench.controls.limitsOff = !rule.limitsOn
	bench.controls.spare = func(string, time.Time) bool { return rule.spareOpen }
	if rng.IntN(5) == 0 {
		rule.extra = 5
		bench.controls.extra = 5
	}
	bench.setPot("claude", pick(rng, 0, rng.Float64()*400), now)
	bench.gate.mu.Lock()
	pot := bench.gate.providers["claude"].pot
	rule.potUSD, rule.potIsOpen = pot.USD, !pot.Closed
	bench.gate.mu.Unlock()
	return rule, bench
}

func ruleCases(t *testing.T) int {
	if testing.Short() {
		return 5_000
	}
	return 100_000
}

func TestEveryDecisionMatchesThePlainRule(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]int{}
	for seed := range ruleCases(t) {
		rng := rand.New(rand.NewPCG(uint64(seed), 7))
		rule, bench := randomRule(t, rng, zone)
		if slices.ContainsFunc(rule.logins, func(l plainLogin) bool {
			return 0 < rule.hoursToChange && rule.hoursToChange < l.hoursToReset && slices.Contains(l.owedBy, true)
		}) {
			outcomes["held across a change"]++
		}
		if want, tooClose := rule.someLoginIsOpenToAll(); !tooClose {
			if got := bench.gate.Pot("claude", rule.now).Servable; got != want {
				t.Fatalf("case %d: servable %v, the rule says %v\n%+v", seed, got, want, rule)
			}
			outcomes[fmt.Sprintf("servable %v", want)]++
		}
		for i, key := range append(slices.Clone(rule.keys), config.KeyBudgetKey{Name: "stranger", Mode: "free"}) {
			if i == len(rule.keys) {
				rule.keys = append(rule.keys, key)
			}
			view, reason := bench.serves(key.Name, "claude", rule.now)
			view.End()
			if want := rule.refusedOutright(i); reason != want {
				t.Fatalf("case %d, key %d of %+v: refused %q, the rule says %q", seed, i, rule, reason, want)
			}
			outcomes["refused "+reason]++
			if reason != "" {
				continue
			}
			for l, login := range rule.logins {
				stop := rule.stopsAt(login, i)
				if tooCloseToTell := math.Abs(login.left-stop) < 1e-6 && stop > 0; tooCloseToTell {
					continue
				}
				_, withheld := view.Withheld[string(rune('a'+l))]
				if want := i != 0 && rule.mayNotUse(login, i); withheld != want {
					t.Fatalf("case %d, key %d, login %d: withheld %v, the rule says %v (left %v, stops at %v)\n%+v", seed, i, l, withheld, want, login.left, stop, rule)
				}
				if withheld {
					outcomes["held"]++
				}
			}
			if i == 0 && len(view.Withheld)+len(view.RefusedProviders) > 0 {
				t.Fatalf("case %d: the first key meets a budget rule", seed)
			}
		}
	}
	for _, outcome := range []string{"refused ", "refused pace", "refused spare", "refused hold", "held", "held across a change", "servable true", "servable false"} {
		if outcomes[outcome] < ruleCases(t)/50 {
			t.Errorf("the cases barely reach %q: %v", outcome, outcomes)
		}
	}
	t.Logf("%v", outcomes)
}

func TestKeysStopInOrderAsAProviderRunsOut(t *testing.T) {
	const theUsersPacePerHour = 2
	now := atUTC(t, "2026-12-25T05:00:00Z")
	reset := now.Add(6 * 24 * time.Hour)
	keys := []config.KeyBudgetKey{
		gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("me", "free", "claude", 20.0, 0.0),
		gateKey("other-tool", "free"), gateKey("swarm", "limited"), gateKey("long", "spare"),
	}
	bench := newGateBench(keys...)
	bench.controls.spare = func(provider string, now time.Time) bool {
		pot := bench.gate.Pot(provider, now)
		return pot.Known && pot.USD > theUsersPacePerHour*pot.PaceUSDPerHour
	}
	stoppedAt := map[string]float64{}
	var order []string
	for left := 100.0; left >= 0; left -= 0.25 {
		bench.read(now, gateLogin{id: "a", provider: "claude", used: 100 - left, resets: reset, rate: 15})
		bench.setPot("claude", max(0, (left-45)*15), now)
		for i := len(keys) - 1; i >= 0; i-- {
			name := keys[i].Name
			view, reason := bench.serves(name, "claude", now)
			view.End()
			_, gone := stoppedAt[name]
			if stops := reason != "" || len(view.Withheld) > 0; stops && !gone {
				stoppedAt[name] = left
				order = append(order, name)
			} else if !stops && gone {
				t.Fatalf("%s was served again at %v%%", name, left)
			}
		}
	}
	if want := []string{"long", "swarm", "other-tool", "me"}; !slices.Equal(order, want) {
		t.Fatalf("stopped in the order %v at %v, want %v", order, stoppedAt, want)
	}
	if stoppedAt["me"] >= stoppedAt["other-tool"] {
		t.Errorf("stops: %v", stoppedAt)
	}
}
