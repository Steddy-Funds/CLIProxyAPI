package keybudget

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	modeOff = "off"

	bookLife  = 5 * time.Second
	bookEvery = time.Second

	minRetryAfter  = 61 * time.Second
	unknownCallUSD = 0.25

	seenFor = 6 * time.Hour

	refusedLife = 48 * time.Hour
)

type Gate struct {
	enabled  func(authID string) bool
	ledger   Ledger
	store    Store
	controls Controls
	feed     Feed

	writing       sync.Mutex
	spareOneByOne sync.Mutex

	refills atomic.Pointer[Redeemer]

	mu        sync.Mutex
	policy    *policy
	rates     Rates
	levels    []LoginLevels
	version   uint64
	providers map[string]*provider
	beyond    []beyondPot
	refused   refusals
	overPool  map[string]time.Time

	lastRefused lastRefusals
}

var (
	_ auth.KeyBudget = (*Gate)(nil)
	_ Pots           = (*Gate)(nil)
)

type policy struct {
	config.KeyBudgetsConfig
	zone *time.Location
}

type provider struct {
	book   *book
	pot    *pot
	ready  bool
	loaded bool
	loadAt time.Time
	saved  savedPot

	readLate   *pot
	baselineAt int64

	reserved int64
	inside   map[string]int64
}

type book struct {
	at      time.Time
	version uint64

	asked   []string
	enabled []bool

	enforcing  bool
	known      bool
	spent      bool
	servable   bool
	servableAt time.Time
	logins     []loginBook
	guarantees []owed
	short      []float64
	pace       evenPace
	callUSD    map[string]float64
	lastHour   float64
}

type beyondPot struct {
	key, provider string
	usd           float64
}

type savedPot struct {
	V     int  `json:"v"`
	Ready bool `json:"ready"`
	Pot   *pot `json:"pot,omitempty"`
}

type refusals struct {
	day    string
	loaded bool
	loadAt time.Time
	dirty  bool
	byKey  map[string]Refused
}

func NewGate(block *config.KeyBudgetsConfig, deps Deps, parts Neighbours) *Gate {
	parts = parts.OrNone()
	g := &Gate{
		enabled: deps.Enabled, ledger: parts.Ledger, rates: parts.Rates, store: parts.Store,
		controls: steadyControls{parts.Controls}, feed: parts.Feed,
		providers: map[string]*provider{}, overPool: map[string]time.Time{},
	}
	if g.enabled == nil {
		g.enabled = func(string) bool { return true }
	}
	g.SetConfig(block)
	return g
}

func (g *Gate) SetControls(controls Controls) {
	g.controls = steadyControls{Neighbours{Controls: controls}.OrNone().Controls}
}

func (g *Gate) RefillWith(redeemer *Redeemer) { g.refills.Store(redeemer) }

func (g *Gate) SetRates(rates Rates) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rates = Neighbours{Rates: rates}.OrNone().Rates
	g.version++
}

func (g *Gate) SetConfig(block *config.KeyBudgetsConfig) {
	var next *policy
	if block != nil {
		zone, err := time.LoadLocation(block.Timezone)
		if block.Problem != "" || err != nil {
			return
		}
		next = &policy{KeyBudgetsConfig: *block, zone: zone}
	}
	var dropped map[string]savedPot
	g.mu.Lock()
	g.policy = next
	g.version++
	if !next.enforces() {
		dropped = map[string]savedPot{}
		for name, p := range g.providers {
			if p.pot != nil {
				p.pot, p.readLate, p.saved = nil, nil, savedPot{V: potVersion, Ready: p.ready}
				if p.loaded {
					dropped[name] = p.saved
				}
			}
		}
	}
	g.mu.Unlock()
	for name, saved := range dropped {
		g.store.Save(potKey(name), saved, 0)
	}
}

func (g *Gate) SetLevels(levels []LoginLevels) {
	levels = slices.Clone(levels)
	for i := range levels {
		levels[i].Provider = providerName(levels[i].Provider)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.levels = levels
	g.version++
}

func (g *Gate) Run(ctx context.Context) {
	ticker := time.NewTicker(bookEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			g.Refresh(now)
		}
	}
}

func (g *Gate) Refresh(now time.Time) {
	defer func() {
		if err := recover(); err != nil {
			log.WithField("panic", panicWithoutItsValue(err)).Error("key budgets: refresh failed")
		}
	}()
	g.mu.Lock()
	on, enforces := g.policy != nil, g.policy.enforces()
	names := map[string]bool{}
	for _, login := range g.levels {
		names[login.Provider] = true
	}
	for name := range g.providers {
		names[name] = true
	}
	g.mu.Unlock()
	if enforces {
		for name := range names {
			g.write(name, now)
		}
		g.bookBeyond(now)
	}
	if on {
		g.saveRefused(now)
	}
}

func (g *Gate) SaveBeforeShutdown(now time.Time) {
	g.Refresh(now)
	unsaved := map[string]savedPot{}
	g.mu.Lock()
	for name, p := range g.providers {
		if p.pot != nil && p.loaded && p.readLate == nil {
			p.saved = p.asSaved()
			unsaved[name] = p.saved
		}
	}
	g.mu.Unlock()
	for name, saved := range unsaved {
		g.store.Save(potKey(name), saved, 0)
	}
}

func (p *policy) enforces() bool { return p != nil && enforces(&p.KeyBudgetsConfig) }

func enforces(block *config.KeyBudgetsConfig) bool {
	return block != nil && block.Enforce != config.KeyBudgetEnforceOff
}

func providerName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

func potKey(provider string) string { return "pot:" + provider }

type standing struct {
	name string
	rank int
	mode string
	key  config.KeyBudgetKey
}

func (p *policy) standing(name string) standing {
	for i, key := range p.Keys {
		if key.Name == name {
			return standing{name: name, rank: i, mode: key.Mode, key: key}
		}
	}
	return standing{name: name, rank: -1, mode: config.KeyBudgetModeFree}
}

func (s standing) guarantee(provider string) (config.KeyBudgetGuarantee, bool) {
	if s.mode == config.KeyBudgetModeSpare || s.mode == config.KeyBudgetModeControl {
		return config.KeyBudgetGuarantee{}, false
	}
	for name, guarantee := range s.key.Guarantee {
		if providerName(name) == provider && (guarantee.USDPerDay > 0 || guarantee.USDPerWeek > 0) {
			if guarantee.USDPerDay <= 0 {
				guarantee.USDPerDay = guarantee.USDPerWeek / 7
			}
			return guarantee, true
		}
	}
	return config.KeyBudgetGuarantee{}, false
}

func (s standing) guaranteed() bool {
	for name := range s.key.Guarantee {
		if _, ok := s.guarantee(providerName(name)); ok {
			return true
		}
	}
	return false
}

func (s standing) sharesPot() bool {
	return s.mode == config.KeyBudgetModeLimited || s.mode == config.KeyBudgetModeSpare
}

func (s standing) modeNow(controls Controls, now time.Time) string {
	if s.rank < 0 || s.guaranteed() {
		return s.mode
	}
	answer := controls.Mode(s.name, now)
	switch {
	case answer == modeOff:
		return modeOff
	case s.mode == config.KeyBudgetModeSpare:
		return s.mode
	}
	switch answer {
	case config.KeyBudgetModeFree, config.KeyBudgetModeLimited, config.KeyBudgetModeNitro, config.KeyBudgetModeSpare:
		return answer
	}
	return s.mode
}

func (g *Gate) Admit(key, askedModel string, providers []string, now time.Time) (view auth.View, denied *auth.BudgetDenied) {
	if key == "" {
		return auth.View{}, nil
	}
	g.mu.Lock()
	policy := g.policy
	g.mu.Unlock()
	if policy == nil {
		return auth.View{}, nil
	}
	names := make([]string, 0, len(providers))
	for _, name := range providers {
		if name = providerName(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	who := policy.standing(key)
	report := func(err error, at time.Time) { g.report(who, askedModel, names, err, at) }
	if who.rank == 0 {
		return auth.View{}.ReportingFailures(report), nil
	}
	if len(names) == 0 {
		return auth.View{}, nil
	}

	defer func() {
		if err := recover(); err != nil {
			log.WithField("panic", panicWithoutItsValue(err)).Error("key budgets: admission failed")
			view, denied = auth.View{}, nil
			if who.mode == config.KeyBudgetModeSpare {
				denied = refusalOf(who, names[0], auth.BudgetReasonSpare, now.Add(time.Hour), now)
			}
		}
	}()
	if !policy.enforces() {
		if who.mode == config.KeyBudgetModeSpare {
			return g.deny(who, askedModel, []*auth.BudgetDenied{refusalOf(who, names[0], auth.BudgetReasonSpare, now.Add(time.Hour), now)}, now)
		}
		return auth.View{}.ReportingFailures(report), nil
	}

	g.bookBeyond(now)
	ask := request{standing: who, mode: who.modeNow(g.controls, now), spare: map[string]bool{}}
	if ask.mode == config.KeyBudgetModeSpare {
		g.spareOneByOne.Lock()
		defer g.spareOneByOne.Unlock()
	}
	if ask.mode == config.KeyBudgetModeLimited {
		ask.limited, ask.extraUSD = g.controls.LimitsOn(now), g.controls.ExtraUSD(now)
	}
	books := make([]*book, len(names))
	for i, name := range names {
		books[i] = g.read(name, now)
		if ask.mode == config.KeyBudgetModeSpare {
			ask.spare[name] = g.controls.Spare(name, now)
		}
	}

	var whole []*auth.BudgetDenied
	withheld := map[string]*auth.BudgetDenied{}
	var release, resume func()
	g.mu.Lock()
	func() {
		defer g.mu.Unlock()
		ask.extraUSD -= g.reservedBeyondThePots()
		for i, name := range names {
			p := g.provider(name)
			if no := ask.refusedWhole(policy, p, books[i], name, now); no != nil {
				whole = append(whole, no)
				continue
			}
			ask.withhold(policy, books[i], name, now, withheld)
			if release == nil {
				release, resume = g.reserve(p, books[i], who)
			}
		}
	}()
	if len(whole) == len(names) {
		return g.deny(who, askedModel, whole, now)
	}
	view = auth.NewReservedView(withheld, release, resume).ReportingFailures(report)
	if len(whole) > 0 {
		view.RefusedProviders = make(map[string]*auth.BudgetDenied, len(whole))
		for _, no := range whole {
			view.RefusedProviders[no.Provider] = no
		}
	}
	return view, nil
}

type request struct {
	standing
	mode     string
	limited  bool
	extraUSD float64
	spare    map[string]bool
}

func (r request) refusedWhole(policy *policy, p *provider, b *book, name string, now time.Time) *auth.BudgetDenied {
	spare := r.mode == config.KeyBudgetModeSpare || r.mode == modeOff
	if !b.enforcing || !b.known {
		if spare {
			return refusalOf(r.standing, name, auth.BudgetReasonSpare, now.Add(time.Hour), now)
		}
		return nil
	}
	left := p.left()
	switch {
	case r.mode == modeOff:
		return refusalOf(r.standing, name, auth.BudgetReasonSpare, now.Add(time.Hour), now)
	case spare && !r.spare[name]:
		opens := now.Add(wait(policy.Spare.OpenHours*b.pace.usdPerHour-left, b.pace.usdPerHour))
		return refusalOf(r.standing, name, auth.BudgetReasonSpare, opens, now)
	case spare || !r.limited || p.pot == nil:
		return nil
	case p.insideLeft(b, r.name) > 0:
		return nil
	case !p.pot.Closed && left > 0, r.extraUSD > 0:
		return nil
	}
	if b.pace.usdPerHour > 0 {
		return refusalOf(r.standing, name, auth.BudgetReasonPace, p.pot.opensAt(left, b.pace, now), now)
	}
	reason := auth.BudgetReasonPace
	if slices.ContainsFunc(b.logins, loginBook.owesAGuarantee) {
		reason = auth.BudgetReasonHold
	}
	return refusalOf(r.standing, name, reason, b.freesUpAt(now, policy.zone), now)
}

func (r request) withhold(policy *policy, b *book, name string, now time.Time, withheld map[string]*auth.BudgetDenied) {
	if !b.enforcing {
		return
	}
	place := b.place(r.name)
	for _, login := range b.logins {
		if w, yes := login.withholds(place); yes {
			withheld[login.authID] = refusalOf(r.standing, name, auth.BudgetReasonHold, w.freesUpAt(now, policy.zone), now)
		}
	}
}

func refusalOf(who standing, provider, reason string, opens, now time.Time) *auth.BudgetDenied {
	if earliest := now.Add(minRetryAfter); opens.Before(earliest) {
		opens = earliest
	}
	return &auth.BudgetDenied{Key: who.name, Provider: provider, Reason: reason, RetryAt: opens}
}

func (g *Gate) deny(who standing, askedModel string, all []*auth.BudgetDenied, now time.Time) (auth.View, *auth.BudgetDenied) {
	first := slices.MinFunc(all, func(a, b *auth.BudgetDenied) int { return a.RetryAt.Compare(b.RetryAt) })
	g.refuse(who, askedModel, first, now)
	return auth.View{}, first
}

func (g *Gate) refuse(who standing, askedModel string, denied *auth.BudgetDenied, now time.Time) {
	g.lastRefused.add(who.name, askedModel, denied, now)
	g.count(who, denied.Provider, denied.Reason, now)
}

func (b *book) place(key string) int {
	return slices.IndexFunc(b.guarantees, func(o owed) bool { return o.key == key })
}

func (b *book) freesUpAt(now time.Time, zone *time.Location) time.Time {
	next := now.Add(week)
	for _, login := range b.logins {
		if opens := login.week.freesUpAt(now, zone); login.week.known && opens.Before(next) {
			next = opens
		}
	}
	return next
}

func (p *provider) left() float64 {
	if p.pot == nil {
		return 0
	}
	return p.pot.USD - usdOf(p.reserved)
}

func (g *Gate) reservedBeyondThePots() (usd float64) {
	for _, p := range g.providers {
		if p.pot != nil {
			usd += max(0, -p.left())
		}
	}
	return usd
}

func (p *provider) insideLeft(b *book, key string) float64 {
	place := b.place(key)
	if place < 0 {
		return 0
	}
	return b.guarantees[place].leftToday() - usdOf(p.inside[key])
}

func usdOf(micros int64) float64 { return float64(micros) / 1e6 }

func (g *Gate) reserve(p *provider, b *book, who standing) (release, resume func()) {
	if !who.sharesPot() || !b.enforcing || !b.known {
		return nil, nil
	}
	usd := int64(b.callUSD[who.name] * 1e6)
	change := func(delta int64) { p.reserved += delta }
	if p.insideLeft(b, who.name) > 0 {
		if p.inside == nil {
			p.inside = map[string]int64{}
		}
		change = func(delta int64) { p.inside[who.name] += delta }
	}
	change(usd)
	adjust := func(delta int64) {
		g.mu.Lock()
		defer g.mu.Unlock()
		change(delta)
	}
	return func() { adjust(-usd) }, func() { adjust(usd) }
}

func (g *Gate) Release(view auth.View) { view.End() }

func (g *Gate) HoldsInForce(name string, now time.Time) bool {
	return g.bookSays(name, now, func(b *book) bool { return b.enforcing && b.known && len(b.guarantees) > 0 })
}

func (g *Gate) Enforcing(name string, now time.Time) bool {
	return g.bookSays(name, now, func(b *book) bool { return b.enforcing })
}

func (g *Gate) bookSays(name string, now time.Time, says func(*book) bool) (yes bool) {
	defer func() {
		if err := recover(); err != nil {
			log.WithField("panic", panicWithoutItsValue(err)).Error("key budgets: the provider's book can't be read")
			yes = false
		}
	}()
	g.mu.Lock()
	enforces := g.policy.enforces()
	g.mu.Unlock()
	return enforces && says(g.read(providerName(name), now))
}

func (g *Gate) Pot(name string, now time.Time) PotState {
	name = providerName(name)
	g.mu.Lock()
	enforces := g.policy.enforces()
	g.mu.Unlock()
	if !enforces {
		return PotState{}
	}
	b := g.read(name, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.provider(name).state(b, now)
}

func (p *provider) state(b *book, now time.Time) PotState {
	if !b.enforcing || !b.known || p.pot == nil {
		return PotState{}
	}
	return PotState{
		Known: true, Servable: b.servable, USD: max(0, p.left()), CapUSD: b.pace.capUSD,
		PaceUSDPerHour: b.pace.usdPerHour, LimitedUSDLastHour: b.lastHour,
		OpensAt: p.pot.opensAt(p.left(), b.pace, now), LowSince: p.pot.LowSince, ServableAt: b.servableAt,
	}
}

func (g *Gate) report(who standing, askedModel string, names []string, err error, now time.Time) {
	defer func() {
		if panicked := recover(); panicked != nil {
			log.WithField("panic", panicWithoutItsValue(panicked)).Error("key budgets: report failed")
		}
	}()
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if no, ok := errors.AsType[*auth.BudgetDenied](err); ok {
		g.refuse(who, askedModel, no, now)
		return
	}
	if noLogin, ok := errors.AsType[interface {
		error
		UsedUp() (provider string, opens time.Time, usedUp bool)
	}](err); ok {
		if provider, opens, usedUp := noLogin.UsedUp(); usedUp {
			g.lastRefused.add(who.name, askedModel, refusalOf(who, provider, auth.BudgetReasonEmpty, opens, now), now)
		}
	}
	status, ok := errors.AsType[interface {
		error
		StatusCode() int
	}](err)
	if ok && status.StatusCode() != 0 && status.StatusCode() != http.StatusTooManyRequests && status.StatusCode() != http.StatusServiceUnavailable {
		return
	}
	g.mu.Lock()
	enforces := g.policy.enforces()
	g.mu.Unlock()
	if !enforces || len(names) == 0 {
		return
	}
	g.refills.Load().Refused(who.name, who.modeNow(g.controls, now), names, err, now)
	for _, name := range names {
		if !g.read(name, now).spent {
			return
		}
	}
	g.count(who, names[0], auth.BudgetReasonEmpty, now)
}

func (g *Gate) count(who standing, provider, reason string, now time.Time) {
	g.mu.Lock()
	g.refusedToday(now)
	counts := g.refused.byKey[who.name]
	switch reason {
	case auth.BudgetReasonPace:
		counts.Pace++
	case auth.BudgetReasonHold:
		counts.Hold++
	case auth.BudgetReasonSpare:
		counts.Spare++
	case auth.BudgetReasonEmpty:
		counts.Empty++
	}
	g.refused.byKey[who.name] = counts
	g.refused.dirty = true
	g.mu.Unlock()
	if who.guaranteed() {
		g.feed.Add(Event{At: now, Kind: EventGuaranteedRefused, Provider: provider, Key: who.name, Reason: reason})
	}
}
