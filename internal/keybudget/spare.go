package keybudget

import (
	"context"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	ClosedUsed      = "used"
	ClosedSwarmBack = "swarm_back"
	ClosedStale     = "stale"
)

const (
	spareKey               = "spare"
	closesWhenUnknownFor   = 10 * time.Minute
	closesWhenUnservedFor  = 10 * time.Minute
	levelsAheadAtMost      = 5 * time.Minute
	hoursThatFitATime      = 10 * 365 * 24
	statusExpectsUntilHour = 8
)

type spareSpell struct {
	Open         bool      `json:"open"`
	Since        time.Time `json:"since"`
	LastClosedAt time.Time `json:"last_closed_at"`
	ClosedReason string    `json:"closed_reason"`
	CountedSince time.Time `json:"counted_since"`

	drainedBy     string
	drainedAt     time.Time
	unknownSince  time.Time
	unservedSince time.Time
}

type spareState struct {
	V         int                   `json:"v"`
	Providers map[string]spareSpell `json:"providers"`
}

type spareSpells struct {
	ticking sync.Mutex

	mu      sync.Mutex
	loaded  bool
	unsaved bool
	at      map[string]spareSpell

	countsAnew bool
}

type potView struct {
	enforcing   bool
	known       bool
	pot         PotState
	opensAtUSD  float64
	closesAtUSD float64
	openHours   float64
}

func (c *Control) Spare(provider string, now time.Time) bool {
	c.spare.mu.Lock()
	spell := c.spare.at[provider]
	open := c.spare.loaded && !c.spare.countsAnew && spell.serves()
	c.spare.mu.Unlock()
	if !open {
		return false
	}
	view := c.look(provider, now)
	if !view.known {
		return false
	}
	if view.isAboveTheKeep() {
		return true
	}
	c.spare.mu.Lock()
	if spell = c.spare.at[provider]; spell.serves() {
		spell.drainedBy, spell.drainedAt = view.whoDrainedIt(), now
		c.spare.at[provider] = spell
	}
	c.spare.mu.Unlock()
	c.wakeUp()
	return false
}

func (c *Control) look(provider string, now time.Time) (view potView) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.WithField("panic", panicWithoutItsValue(recovered)).Errorf("key budgets: spare of %s can't be judged", provider)
			view = potView{enforcing: view.enforcing}
		}
	}()
	c.mu.RLock()
	cfg, changesKnown := c.cfg, c.loaded
	c.mu.RUnlock()
	if !enforces(cfg) || c.deps.Enforcing == nil || !c.deps.Enforcing(provider, now) {
		return view
	}
	view.enforcing = true
	if !changesKnown || !c.freshLevels(provider, now) {
		return view
	}
	pot := c.n.Pots.Pot(provider, now)
	for _, number := range []float64{pot.USD, pot.CapUSD, pot.PaceUSDPerHour, pot.LimitedUSDLastHour} {
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return view
		}
	}
	if !pot.Known || pot.PaceUSDPerHour < 0 {
		return view
	}
	view.known, view.pot = true, pot
	view.openHours = min(cfg.Spare.OpenHours, hoursThatFitATime)
	view.opensAtUSD, view.closesAtUSD = view.openHours*pot.PaceUSDPerHour, min(cfg.Spare.KeepHours, hoursThatFitATime)*pot.PaceUSDPerHour
	return view
}

func (c *Control) enabled(login LoginLevels) bool {
	if c.deps.Enabled == nil {
		return true
	}
	return orWhenItPanics(false, func() bool { return c.deps.Enabled(login.AuthID) })
}

func (c *Control) levels() []LoginLevels {
	if c.deps.Levels == nil {
		return nil
	}
	return orWhenItPanics(nil, c.deps.Levels)
}

func (c *Control) freshLevels(provider string, now time.Time) bool {
	return slices.ContainsFunc(c.levels(), func(login LoginLevels) bool {
		age := now.Sub(login.ReadAt)
		return login.Provider == provider && c.enabled(login) && age < levelsStaleAfter && age > -levelsAheadAtMost
	})
}

func (v potView) anyPace() bool { return v.pot.PaceUSDPerHour > 0 }

func (v potView) isAboveTheKeep() bool { return v.anyPace() && v.pot.USD > v.closesAtUSD }

func (v potView) whoDrainedIt() string {
	limitedKeysDrainIt := v.anyPace() && v.pot.LimitedUSDLastHour > v.pot.PaceUSDPerHour
	if limitedKeysDrainIt {
		return ClosedSwarmBack
	}
	return ClosedUsed
}

func (v potView) waits(spell spareSpell, now time.Time) time.Duration {
	needed := hoursLong(v.openHours)
	if spell.CountedSince.IsZero() {
		return needed
	}
	return max(0, needed-now.Sub(spell.CountedSince))
}

func hoursLong(hours float64) time.Duration {
	return time.Duration(min(max(hours, 0), hoursThatFitATime) * float64(time.Hour))
}

func (c *Control) tickSpare(now time.Time) {
	s := &c.spare
	s.ticking.Lock()
	defer s.ticking.Unlock()
	if !c.loadSpare() {
		return
	}
	s.closeWhatCountsAnew(now)
	for _, provider := range c.spareProviders() {
		view := c.look(provider, now)
		s.mu.Lock()
		before := s.at[provider]
		after := before.step(view, now)
		turns := after.Open != before.Open
		switch {
		case !turns:
			s.at[provider] = after
			s.unsaved = s.unsaved || after.stored() != before.stored()
		case before.Open:
			s.at[provider] = before.refusesUntilItsEndIsSaved(after)
		}
		s.mu.Unlock()
		if !turns {
			continue
		}
		next := s.copy()
		next.Providers[provider] = after
		if errSave := c.n.Store.SaveNow(context.Background(), spareKey, next, 0); errSave != nil {
			log.Warnf("key budgets: spare of %s stays closed, and its status waits until it can be saved: %v", provider, errSave)
			continue
		}
		s.mu.Lock()
		s.at[provider], s.unsaved = after, false
		s.mu.Unlock()
	}
	s.mu.Lock()
	unsaved := s.unsaved
	s.unsaved = false
	s.mu.Unlock()
	if !unsaved {
		return
	}
	if errSave := c.n.Store.SaveNow(context.Background(), spareKey, s.copy(), 0); errSave != nil {
		s.mu.Lock()
		s.unsaved = true
		s.mu.Unlock()
	}
}

func (s *spareSpells) countAnew() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.countsAnew = true
}

func (s *spareSpells) closeWhatCountsAnew(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.countsAnew {
		return
	}
	s.countsAnew = false
	for provider, spell := range s.at {
		s.unsaved = s.unsaved || !spell.CountedSince.IsZero()
		spell.CountedSince = time.Time{}
		if spell.serves() {
			spell.drainedBy, spell.drainedAt = ClosedStale, now
		}
		s.at[provider] = spell
	}
}

func (s spareSpell) serves() bool { return s.Open && s.drainedBy == "" }

func (s spareSpell) step(view potView, now time.Time) spareSpell {
	if s.Open && s.drainedBy != "" {
		return s.close(s.drainedBy, s.drainedAt)
	}
	if !view.known {
		if s.unknownSince.IsZero() || s.unknownSince.After(now) {
			s.unknownSince = now
		}
		if now.Sub(s.unknownSince) < closesWhenUnknownFor {
			return s
		}
		if !view.enforcing {
			s.CountedSince = time.Time{}
		}
		return s.close(ClosedStale, now)
	}
	s.unknownSince = time.Time{}
	if s.CountedSince.IsZero() || s.CountedSince.After(now) {
		s.CountedSince = *At(now)
	}
	if view.pot.Servable {
		s.unservedSince = time.Time{}
	} else if s.unservedSince.IsZero() || s.unservedSince.After(now) {
		s.unservedSince = now
	}
	switch {
	case s.Open && !view.isAboveTheKeep():
		return s.close(view.whoDrainedIt(), now)
	case s.Open && !view.pot.Servable && now.Sub(s.unservedSince) >= closesWhenUnservedFor:
		return s.close(ClosedUsed, now)
	case !s.Open && view.pot.Servable && view.isAboveTheKeep() && view.pot.USD >= view.opensAtUSD && view.waits(s, now) == 0:
		opened := *At(now)
		if sharesATime := !opened.After(s.Since); sharesATime {
			opened = s.Since.Add(time.Second)
		}
		s.Open, s.Since, s.drainedBy, s.ClosedReason = true, opened, "", ""
	}
	return s
}

func (s spareSpell) refusesUntilItsEndIsSaved(end spareSpell) spareSpell {
	s.drainedBy, s.drainedAt = end.ClosedReason, end.LastClosedAt
	return s
}

func (s spareSpell) close(reason string, now time.Time) spareSpell {
	if s.Open {
		s.Open, s.drainedBy, s.ClosedReason, s.LastClosedAt = false, "", reason, *At(now)
	}
	return s
}

func (s spareSpell) stored() spareSpell {
	s.drainedBy, s.drainedAt, s.unknownSince, s.unservedSince = "", time.Time{}, time.Time{}, time.Time{}
	return s
}

func (s *spareSpells) copy() spareState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return spareState{V: recordsVersion, Providers: maps.Clone(s.at)}
}

func (c *Control) loadSpare() bool {
	s := &c.spare
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if loaded {
		return true
	}
	var kept spareState
	found, errLoad := c.n.Store.Load(spareKey, &kept)
	if errLoad != nil || found && kept.V != recordsVersion {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.Copy(s.at, kept.Providers)
	s.loaded = true
	return true
}

func (c *Control) spareProviders() []string {
	seen := map[string]bool{}
	for _, login := range c.levels() {
		seen[login.Provider] = true
	}
	c.spare.mu.Lock()
	for provider := range c.spare.at {
		seen[provider] = true
	}
	c.spare.mu.Unlock()
	return slices.Sorted(maps.Keys(seen))
}

func (c *Control) spareStatus(provider string, now time.Time) *Spare {
	c.spare.mu.Lock()
	spell, loaded := c.spare.at[provider], c.spare.loaded
	c.spare.mu.Unlock()
	if !loaded {
		return nil
	}
	view := c.look(provider, now)
	status := &Spare{Open: spell.Open, Since: At(spell.Since), LastClosedAt: At(spell.LastClosedAt)}
	if spell.ClosedReason != "" {
		status.ClosedReason = &spell.ClosedReason
	}
	if !view.known {
		return status
	}
	until := c.nextMorning(now)
	status.OpensAtUSD, status.ClosesAtUSD = shownUSD(view.opensAtUSD), shownUSD(view.closesAtUSD)
	status.USDNow = shownUSD(view.now(spell))
	expected, _ := view.expect(spell, until.Sub(now), now)
	status.USDExpected, status.ExpectedUntil = shownUSD(expected), At(until)
	status.EarliestOpenAt = view.earliest(spell, now)
	return status
}

func shownUSD(usd float64) *float64 {
	rounded := roundUSD(usd)
	return &rounded
}

func (c *Control) nextMorning(now time.Time) time.Time {
	c.mu.RLock()
	local := now.In(c.zone)
	c.mu.RUnlock()
	year, month, day := local.Date()
	morning := time.Date(year, month, day, statusExpectsUntilHour, 0, 0, 0, local.Location())
	if !morning.After(now) {
		morning = time.Date(year, month, day+1, statusExpectsUntilHour, 0, 0, 0, local.Location())
	}
	return morning
}

func (v potView) now(spell spareSpell) float64 {
	if !spell.serves() || !v.isAboveTheKeep() {
		return 0
	}
	return max(0, v.pot.USD-v.closesAtUSD)
}

func (v potView) expect(spell spareSpell, ahead time.Duration, now time.Time) (usd float64, opens time.Time) {
	fills := v.pot.PaceUSDPerHour - v.pot.LimitedUSDLastHour
	serves, everServes := v.servesIn(now)
	if !everServes || !v.anyPace() || !spell.serves() && v.neverHoldsEnoughToOpen() {
		return 0, time.Time{}
	}
	wait := serves
	if !spell.serves() {
		wait = max(wait, v.waits(spell, now))
		if missing := v.opensAtUSD - v.pot.USD; missing > 0 {
			if fills <= 0 {
				return 0, time.Time{}
			}
			wait = max(wait, hoursLong(missing/fills))
		}
	}
	if wait > ahead {
		return 0, time.Time{}
	}
	usdThen := v.pot.USD + fills*wait.Hours()
	if v.pot.CapUSD > 0 {
		usdThen = min(usdThen, max(v.pot.CapUSD, v.pot.USD))
	}
	drainedBeforeItOpens := !spell.serves() && fills < 0 && usdThen < v.opensAtUSD
	if drainedBeforeItOpens {
		return 0, time.Time{}
	}
	if !spell.serves() || serves > 0 {
		opens = now.Add(wait)
	}
	return max(0, usdThen+fills*(ahead-wait).Hours()-v.closesAtUSD), opens
}

func (v potView) servesIn(now time.Time) (wait time.Duration, ever bool) {
	if v.pot.Servable {
		return 0, true
	}
	return max(0, v.pot.ServableAt.Sub(now)), !v.pot.ServableAt.IsZero()
}

func (v potView) neverHoldsEnoughToOpen() bool {
	return v.pot.CapUSD > 0 && v.pot.CapUSD < v.opensAtUSD
}

func (v potView) earliest(spell spareSpell, now time.Time) *time.Time {
	serves, everServes := v.servesIn(now)
	if spell.serves() || !everServes || !v.anyPace() || v.neverHoldsEnoughToOpen() {
		return nil
	}
	missing := max(0, v.opensAtUSD-v.pot.USD) / v.pot.PaceUSDPerHour
	return At(now.Add(max(serves, v.waits(spell, now), hoursLong(missing))))
}

func (c *Control) Forecast(hours int, now time.Time) Forecast {
	ahead := time.Duration(hours) * time.Hour
	forecast := Forecast{Version: StatusVersion, Now: *At(now), Hours: hours, Providers: []ProviderForecast{}}
	levels := c.levels()
	for _, provider := range c.spareProviders() {
		item := ProviderForecast{Provider: provider, ResetsExpiring: []ResetExpiring{}}
		for _, login := range levels {
			if login.Provider != provider || !login.FreeResetsKnown || login.FreeResets <= 0 || !c.enabled(login) ||
				!login.FreeUntil.After(now) || login.FreeUntil.After(now.Add(ahead)) {
				continue
			}
			item.ResetsExpiring = append(item.ResetsExpiring, ResetExpiring{Login: login.Masked, Index: login.Index, At: *At(login.FreeUntil)})
		}
		slices.SortStableFunc(item.ResetsExpiring, func(a, b ResetExpiring) int { return a.At.Compare(b.At) })

		c.spare.mu.Lock()
		spell, loaded := c.spare.at[provider], c.spare.loaded
		c.spare.mu.Unlock()
		if view := c.look(provider, now); loaded && view.known {
			spareNow := roundUSD(view.now(spell))
			expected, opens := view.expect(spell, ahead, now)
			expected = roundUSD(expected)
			limited := roundUSD(max(0, view.pot.USD+view.pot.PaceUSDPerHour*ahead.Hours()))
			item.SpareNowUSD, item.SpareExpectedUSD, item.LimitedExpectedUSD = &spareNow, &expected, &limited
			item.SpareOpensAt = At(opens)
		}
		forecast.Providers = append(forecast.Providers, item)
	}
	return forecast
}
