package keybudget

import (
	"maps"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const (
	potSavedEvery  = time.Minute
	loadAgainAfter = time.Minute
)

func (g *Gate) provider(name string) *provider {
	p := g.providers[name]
	if p == nil {
		p = &provider{}
		g.providers[name] = p
	}
	return p
}

func (g *Gate) read(name string, now time.Time) *book {
	if b := g.fresh(name, now); b != nil {
		return b
	}
	g.writing.Lock()
	defer g.writing.Unlock()
	if b := g.fresh(name, now); b != nil {
		return b
	}
	return g.writeLocked(name, now)
}

func (g *Gate) write(name string, now time.Time) {
	g.writing.Lock()
	defer g.writing.Unlock()
	g.writeLocked(name, now)
}

func (g *Gate) fresh(name string, now time.Time) *book {
	g.mu.Lock()
	version := g.version
	var b *book
	if p := g.providers[name]; p != nil {
		b = p.book
	}
	g.mu.Unlock()
	if b == nil || b.version != version || now.Sub(b.at).Abs() > bookLife {
		return nil
	}
	for i, authID := range b.asked {
		if g.enabled(authID) != b.enabled[i] {
			return nil
		}
	}
	return b
}

type potUse struct {
	who           standing
	sinceBase     float64
	sinceNext     float64
	pastGuarantee float64
}

func meterPerListed(spend Spend) float64 {
	if spend.USD <= 0 {
		return 1
	}
	return spend.MeterUSD / spend.USD
}

func (g *Gate) writeLocked(name string, now time.Time) *book {
	g.mu.Lock()
	policy, levels, rates, version := g.policy, g.levels, g.rates, g.version
	p := g.provider(name)
	loadNow := !p.loaded && !now.Before(p.loadAt)
	g.mu.Unlock()
	if !policy.enforces() {
		return &book{at: now, version: version}
	}
	if loadNow {
		g.loadPot(policy, name, p, now)
	}

	g.mu.Lock()
	ready := p.ready
	base, holdsAPot := time.Time{}, p.pot != nil
	if holdsAPot {
		base = p.pot.Base
	}
	g.mu.Unlock()
	ready = ready || rates.Check(name).Ready

	b := g.compute(policy, levels, rates, name, now)
	b.version = version
	b.enforcing = policy.Enforce == config.KeyBudgetEnforceOn || ready
	next, merges := now.Truncate(time.Hour).Add(-seenFor), g.mergesOfEarlierUse()
	if base.IsZero() || base.After(now) {
		base = next
	}
	var uses []potUse
	if countsForAPot := b.enforcing && (b.known || holdsAPot); countsForAPot {
		uses = g.usesOf(policy, b, name, base, next, now)
	}
	mergedMeanwhile := g.mergesOfEarlierUse() != merges

	g.mu.Lock()
	if g.policy != policy {
		g.mu.Unlock()
		return b
	}
	p.ready = ready
	if b.enforcing && b.known && p.pot == nil {
		p.pot = newPot(b.pace, uses, next, now)
	}
	if b.enforcing && p.pot != nil && (p.baselineAt != merges || mergedMeanwhile) {
		p.pot.countFrom(uses, next)
		p.baselineAt = merges
	}
	if b.enforcing && b.known {
		if p.readLate != nil {
			p.pot.goOnFrom(p.readLate, b.pace, now)
			p.readLate = nil
		}
		g.settlePot(p, b, uses, name, next, now)
	}
	p.book = b
	g.notePool(b, name, now)
	saved, dirty := p.toSave(now)
	g.mu.Unlock()
	if dirty {
		g.store.Save(potKey(name), saved, 0)
	}
	return b
}

func (g *Gate) loadPot(policy *policy, name string, p *provider, now time.Time) {
	var saved savedPot
	found, err := g.store.Load(potKey(name), &saved)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.policy != policy {
		return
	}
	if err != nil && p.loadAt.IsZero() {
		log.WithError(err).Warn("key budgets: the pot can't be read, so it starts full")
	}
	if storeFailed := err != nil && !found; storeFailed {
		p.loadAt = now.Add(loadAgainAfter)
		return
	}
	p.loaded = true
	if !found || err != nil || saved.V != potVersion {
		return
	}
	p.ready, p.saved = p.ready || saved.Ready, saved.copy()
	if p.pot != nil {
		p.readLate = saved.Pot
	} else if p.pot = saved.Pot; p.pot != nil {
		p.pot.countFromTheStart()
	}
}

func (g *Gate) compute(policy *policy, levels []LoginLevels, rates Rates, name string, now time.Time) *book {
	b := &book{at: now, callUSD: map[string]float64{}}
	allRead := true
	var fresh []LoginLevels
	for _, login := range levels {
		if login.Provider != name {
			continue
		}
		on := g.enabled(login.AuthID)
		b.asked, b.enabled = append(b.asked, login.AuthID), append(b.enabled, on)
		switch {
		case !on:
		case now.Sub(login.ReadAt) > levelLife:
			allRead = false
		default:
			fresh = append(fresh, login)
		}
	}
	change := changeAhead(name, rates, now)
	b.logins = readLogins(fresh, rates, change, now)
	b.known = slices.ContainsFunc(b.logins, func(l loginBook) bool { return l.week.known })
	b.spent = allRead && len(b.logins) > 0 &&
		!slices.ContainsFunc(b.logins, func(l loginBook) bool { return !l.spent() })
	if !b.known {
		return b
	}

	b.guarantees = g.owedAt(policy, name, now, now)
	b.short = placeHolds(b.logins, b.guarantees, policy.HoldMargin, policy.CushionPercent, now, policy.zone)
	b.pace = evenPaceOf(b.logins, policy.BurstHours, now)
	b.servable = slices.ContainsFunc(b.logins, loginBook.servesAKeyWithoutAGuarantee)
	if !b.servable {
		b.servableAt = g.firstResetThatOpensALogin(policy, fresh, rates, change, name, b.logins, now)
	}
	return b
}

func (g *Gate) firstResetThatOpensALogin(policy *policy, levels []LoginLevels, rates Rates, change worthChange, name string, logins []loginBook, now time.Time) time.Time {
	var resets []time.Time
	for _, login := range logins {
		for _, w := range [...]window{login.week, login.short} {
			if w.read && w.left < 100 {
				resets = append(resets, w.resetsAt)
			}
		}
	}
	slices.SortFunc(resets, time.Time.Compare)
	for _, at := range resets {
		then := readLogins(levels, rates, change, at)
		placeHolds(then, g.owedAt(policy, name, at, now), policy.HoldMargin, policy.CushionPercent, at, policy.zone)
		if slices.ContainsFunc(then, loginBook.servesAKeyWithoutAGuarantee) {
			return at
		}
	}
	return time.Time{}
}

func (g *Gate) owedAt(policy *policy, name string, at, now time.Time) (guarantees []owed) {
	today := dayOf(at, policy.zone)
	for _, key := range policy.Keys {
		who := policy.standing(key.Name)
		guarantee, ok := who.guarantee(name)
		if !ok {
			continue
		}
		used := func(since time.Time) float64 {
			return g.ledger.Sum(Filter{Key: who.name, Provider: name, Since: since}, now).USD
		}
		guarantees = append(guarantees, owed{
			key: who.name, day: guarantee.USDPerDay, week: guarantee.USDPerWeek,
			today: used(today), lastWeek: used(at.Add(-week)), usedSince: used,
		})
	}
	return guarantees
}

func (g *Gate) usesOf(policy *policy, b *book, name string, base, next, now time.Time) []potUse {
	thisHour := now.Truncate(time.Hour)
	var uses []potUse
	for _, key := range policy.Keys {
		who := policy.standing(key.Name)
		if !who.sharesPot() {
			continue
		}
		used := func(since, until time.Time) Spend {
			return g.ledger.Sum(Filter{Key: who.name, Provider: name, Since: since, Until: until}, now)
		}
		sinceBase := used(base, time.Time{})
		use := potUse{who: who, sinceBase: sinceBase.MeterUSD, sinceNext: sinceBase.MeterUSD}
		if !base.Equal(next) {
			use.sinceNext = used(next, time.Time{}).MeterUSD
		}
		if place := b.place(who.name); place >= 0 {
			owed := b.guarantees[place]
			listed := owed.today - owed.day
			if owed.week > 0 {
				listed = max(listed, owed.lastWeek-owed.week)
			}
			use.pastGuarantee = max(0, listed) * meterPerListed(sinceBase)
		}
		uses = append(uses, use)

		if b.callUSD[who.name] = g.ledger.Recent(who.name, name, now); b.callUSD[who.name] <= 0 {
			b.callUSD[who.name] = unknownCallUSD
		}
		if who.mode == config.KeyBudgetModeLimited {
			gone := float64(now.Sub(thisHour)) / float64(time.Hour)
			b.lastHour += used(thisHour, time.Time{}).MeterUSD + (1-gone)*used(thisHour.Add(-time.Hour), thisHour).MeterUSD
		}
	}
	return uses
}

type ledgerThatReadsEarlierUse interface {
	MergesOfEarlierUse() int64
}

func (g *Gate) mergesOfEarlierUse() int64 {
	if book, reads := g.ledger.(ledgerThatReadsEarlierUse); reads {
		return book.MergesOfEarlierUse()
	}
	return 0
}

func newPot(pace evenPace, uses []potUse, base, now time.Time) *pot {
	p := &pot{V: potVersion, USD: pace.capUSD, At: now}
	p.countFrom(uses, base)
	return p
}

func (p *pot) countFrom(uses []potUse, base time.Time) {
	p.Base, p.Seen = base, make(map[string]float64, len(uses))
	for i := range uses {
		uses[i].sinceBase = uses[i].sinceNext
		p.Seen[uses[i].who.name] = uses[i].sinceNext
	}
}

func (p *pot) countFromTheStart() {
	for key := range p.Seen {
		p.Seen[key] = 0
	}
}

func (g *Gate) settlePot(p *provider, b *book, uses []potUse, name string, next, now time.Time) {
	p.pot.fill(b.pace, now)
	seen := make(map[string]float64, len(uses))
	for _, use := range uses {
		before, known := p.pot.Seen[use.who.name]
		seen[use.who.name] = use.sinceNext
		if !known {
			continue
		}
		usd := max(0, use.sinceBase-before)
		if b.place(use.who.name) >= 0 {
			usd = min(usd, use.pastGuarantee)
		}
		if over := p.pot.pay(usd); over > 0 && use.who.mode == config.KeyBudgetModeLimited {
			g.beyond = append(g.beyond, beyondPot{key: use.who.name, provider: name, usd: over})
		}
	}
	if next.After(p.pot.Base) || !p.pot.Base.Before(now) {
		p.pot.Base = next
	}
	p.pot.Seen = seen
	p.pot.settle(b.pace, now)
}

func (p *provider) toSave(now time.Time) (savedPot, bool) {
	last := p.saved.Pot
	if !p.loaded || p.readLate != nil || p.ready == p.saved.Ready && (p.pot == nil) == (last == nil) && (p.pot == nil ||
		p.pot.Closed == last.Closed && p.pot.LowSince.Equal(last.LowSince) &&
			p.pot.Base.Equal(last.Base) && maps.Equal(p.pot.Seen, last.Seen) &&
			now.Sub(last.At) < potSavedEvery) {
		return savedPot{}, false
	}
	p.saved = p.asSaved()
	return p.saved, true
}

func (p *provider) asSaved() savedPot {
	return savedPot{V: potVersion, Ready: p.ready, Pot: p.pot}.copy()
}

func (s savedPot) copy() savedPot {
	if s.Pot != nil {
		pot := *s.Pot
		pot.Seen = maps.Clone(pot.Seen)
		s.Pot = &pot
	}
	return s
}

func (g *Gate) bookBeyond(now time.Time) {
	g.mu.Lock()
	policy, beyond := g.policy, g.beyond
	g.beyond = nil
	g.mu.Unlock()
	if policy == nil {
		return
	}
	for _, over := range beyond {
		who := policy.standing(over.key)
		if !g.controls.LimitsOn(now) || g.controls.ExtraUSD(now) > 0 || who.modeNow(g.controls, now) != who.mode {
			g.controls.Overspent(over.key, over.provider, over.usd, now)
		}
	}
}

func (g *Gate) notePool(b *book, name string, now time.Time) {
	pool, need, sized := 0.0, 0.0, b.known
	for _, login := range b.logins {
		sized = sized && login.week.known
		pool += 100 * login.week.evenRate(now)
	}
	for _, guarantee := range b.guarantees {
		if guarantee.week > 0 {
			need += min(guarantee.week, 7*guarantee.day)
		} else {
			need += 7 * guarantee.day
		}
	}
	if !sized || need <= pool {
		delete(g.overPool, name)
	} else if g.overPool[name].IsZero() {
		g.overPool[name] = now
		log.WithField("provider", name).Warn("key budgets: the guarantees are more than the logins have in a week")
	}
}

type savedRefusals struct {
	V    int                `json:"v"`
	Keys map[string]Refused `json:"keys"`
}

func (g *Gate) refusedToday(now time.Time) {
	zone := time.UTC
	if g.policy != nil {
		zone = g.policy.zone
	}
	if day := dayOf(now, zone).Format(time.DateOnly); day != g.refused.day {
		g.refused = refusals{day: day, loaded: g.refused.day != "", byKey: map[string]Refused{}}
	}
}

func (g *Gate) saveRefused(now time.Time) {
	g.mu.Lock()
	g.refusedToday(now)
	day, loadNow := g.refused.day, !g.refused.loaded && !now.Before(g.refused.loadAt)
	g.mu.Unlock()
	if loadNow {
		var saved savedRefusals
		found, err := g.store.Load("refused:"+day, &saved)
		g.mu.Lock()
		if err != nil && g.refused.loadAt.IsZero() {
			log.WithError(err).Warn("key budgets: today's refusals can't be read")
		}
		if storeFailed := err != nil && !found; storeFailed {
			g.refused.loadAt = now.Add(loadAgainAfter)
		} else if g.refused.day == day && !g.refused.loaded {
			for key, was := range saved.Keys {
				counts := g.refused.byKey[key]
				counts.Pace += was.Pace
				counts.Hold += was.Hold
				counts.Spare += was.Spare
				counts.Empty += was.Empty
				g.refused.byKey[key] = counts
			}
			g.refused.loaded = true
		}
		g.mu.Unlock()
	}
	g.mu.Lock()
	if !g.refused.loaded {
		g.mu.Unlock()
		return
	}
	dirty := g.refused.dirty
	saved := savedRefusals{V: 1, Keys: maps.Clone(g.refused.byKey)}
	day, g.refused.dirty = g.refused.day, false
	g.mu.Unlock()
	if dirty {
		g.store.Save("refused:"+day, saved, refusedLife)
	}
}

func (g *Gate) Describe(status *Status, now time.Time) {
	g.mu.Lock()
	policy := g.policy
	g.refusedToday(now)
	refused := maps.Clone(g.refused.byKey)
	overPool := maps.Clone(g.overPool)
	g.mu.Unlock()
	if policy == nil {
		return
	}
	for i := range status.Keys {
		key := status.Keys[i].Key
		counts := refused[key]
		status.Keys[i].Refused = &counts
		if policy.enforces() || policy.standing(key).mode == config.KeyBudgetModeSpare {
			status.Keys[i].LastRefused = g.lastRefused.of(key, now)
		}
	}
	for i := range status.Providers {
		shown := &status.Providers[i]
		name := providerName(shown.Provider)
		if !policy.enforces() {
			off := false
			shown.Enforcing = &off
			continue
		}
		b := g.read(name, now)
		enforcing := b.enforcing
		shown.Enforcing = &enforcing
		if !b.known {
			continue
		}
		perHour := b.pace.usdPerHour
		shown.PaceUSDPerHour = &perHour
		g.mu.Lock()
		p := g.provider(name)
		pot := p.state(b, now)
		inside := maps.Clone(p.inside)
		g.mu.Unlock()
		if pot.Known {
			shown.Pot = &Pot{USD: pot.USD, CapUSD: pot.CapUSD, OpensAt: At(pot.OpensAt), LowSince: At(pot.LowSince)}
		}
		heldUSD := make([]float64, len(b.guarantees))
		for _, login := range b.logins {
			if !login.week.known {
				continue
			}
			for place, held := range login.week.heldUSD {
				heldUSD[place] += held
			}
			for j := range shown.Logins {
				if shown.Logins[j].Index == login.index {
					held, cushion := login.week.heldAll(), login.cushion
					shown.Logins[j].HeldPercent, shown.Logins[j].CushionPercent = &held, &cushion
				}
			}
		}
		for place, guarantee := range b.guarantees {
			at := slices.IndexFunc(status.Keys, func(k KeyStatus) bool { return k.Key == guarantee.key })
			if at < 0 {
				continue
			}
			key := &status.Keys[at]
			if key.Guarantee == nil {
				key.Guarantee = map[string]GuaranteeStatus{}
			}
			key.Guarantee[name] = GuaranteeStatus{
				DayUSD: guarantee.day, LeftUSD: max(0, guarantee.leftToday()-usdOf(inside[guarantee.key])),
				HeldUSD: heldUSD[place], ShortUSD: b.short[place],
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(overPool)) {
		status.Problems = append(status.Problems, Problem{
			Code: "guarantees_over_pool", Since: overPool[name].UTC().Truncate(time.Second),
			Message: "The guarantees on " + name + " are more than its logins have in a week. The first keys in the list are filled first.",
		})
	}
}
