package keybudget

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type gateUse struct {
	key, provider string
	at            time.Time
	usd           float64
}

type gateLedger struct {
	NoLedger
	mu     sync.Mutex
	uses   []gateUse
	recent map[string]float64
	panics bool

	cacheReadsCountHalf bool

	merges        int64
	beforeNextSum func()
}

func (l *gateLedger) MergesOfEarlierUse() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.merges
}

func (l *gateLedger) mergeEarlierUse(key, provider string, usd float64, at time.Time) {
	l.spend(key, provider, usd, at)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.merges++
}

func (l *gateLedger) Sum(f Filter, now time.Time) Spend {
	l.mu.Lock()
	first := l.beforeNextSum
	l.beforeNextSum = nil
	l.mu.Unlock()
	if first != nil {
		first()
	}
	return l.sum(f, now)
}

func (l *gateLedger) sum(f Filter, _ time.Time) Spend {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.panics {
		panic("ledger")
	}
	total := Spend{}
	for _, use := range l.uses {
		if use.key == f.Key && use.provider == f.Provider && !use.at.Before(f.Since) && (f.Until.IsZero() || use.at.Before(f.Until)) {
			total.USD += use.usd
		}
	}
	total.MeterUSD = total.USD
	if l.cacheReadsCountHalf {
		total.MeterUSD /= 2
	}
	return total
}

func (l *gateLedger) Recent(key, _ string, _ time.Time) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recent[key]
}

func (l *gateLedger) spend(key, provider string, usd float64, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	hour := at.Truncate(time.Hour)
	for i := len(l.uses) - 1; i >= 0 && !l.uses[i].at.Before(hour); i-- {
		if l.uses[i].key == key && l.uses[i].provider == provider && l.uses[i].at.Equal(hour) {
			l.uses[i].usd += usd
			return
		}
	}
	l.uses = append(l.uses, gateUse{key, provider, hour, usd})
}

type gateRates struct {
	mu      sync.Mutex
	perWeek map[string]float64
	perFive map[string]float64
	ready   map[string]bool
	changes map[string]rateChange
	panics  bool
}

type rateChange struct {
	at       time.Time
	usdAfter float64
}

func (*gateRates) Observe([]LoginLevels, Ledger, time.Time) {}
func (*gateRates) OutsideUse(string) int                    { return 0 }

func (r *gateRates) PerPercent(login, window string) (float64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.panics {
		panic("rates")
	}
	table := r.perWeek
	if window == Window5h {
		table = r.perFive
	}
	usd, known := table[login]
	return usd, known
}

func (r *gateRates) ChangeAhead(provider string, now time.Time) (at time.Time, usdPerPercentAfter float64, ahead bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change, known := r.changes[provider]
	if !known || !change.at.After(now) {
		return time.Time{}, 0, false
	}
	return change.at, change.usdAfter, true
}

func (r *gateRates) Check(provider string) CheckState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return CheckState{Ready: r.ready[provider]}
}

type gateStore struct {
	NoStore
	mu     sync.Mutex
	kept   map[string][]byte
	broken error
}

func (s *gateStore) Load(key string, into any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return false, s.broken
	}
	raw, found := s.kept[key]
	if !found {
		return false, nil
	}
	return true, json.Unmarshal(raw, into)
}

func (s *gateStore) Save(key string, value any, _ time.Duration) {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = map[string][]byte{}
	}
	s.kept[key] = raw
}

type gateControls struct {
	mu        sync.Mutex
	modes     map[string]string
	limitsOff bool
	extra     float64
	spare     func(provider string, now time.Time) bool
	over      map[string]float64
	panics    bool
	asked     int
}

func (c *gateControls) ask() func() {
	c.mu.Lock()
	c.asked++
	if c.panics {
		c.mu.Unlock()
		panic("controls")
	}
	return c.mu.Unlock
}

func (c *gateControls) Mode(key string, _ time.Time) string {
	defer c.ask()()
	return c.modes[key]
}

func (c *gateControls) LimitsOn(time.Time) bool {
	defer c.ask()()
	return !c.limitsOff
}

func (c *gateControls) ExtraUSD(time.Time) float64 {
	defer c.ask()()
	return c.extra
}

func (c *gateControls) Overspent(key, _ string, usd float64, _ time.Time) {
	defer c.ask()()
	if c.over == nil {
		c.over = map[string]float64{}
	}
	c.over[key] += usd
	c.extra = max(0, c.extra-usd)
}

func (c *gateControls) Spare(provider string, now time.Time) bool {
	done := c.ask()
	spare := c.spare
	done()
	return spare != nil && spare(provider, now)
}

type gateFeed struct {
	mu     sync.Mutex
	events []Event
}

func (f *gateFeed) Add(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

type gateBench struct {
	block    config.KeyBudgetsConfig
	ledger   *gateLedger
	rates    *gateRates
	store    *gateStore
	controls *gateControls
	feed     *gateFeed

	mu       sync.Mutex
	disabled map[string]bool
	brokenBy any
	gate     *Gate
	learning *learningBook
}

func newGateBench(keys ...config.KeyBudgetKey) *gateBench {
	b := &gateBench{
		block: config.DefaultKeyBudgetsConfig(), ledger: &gateLedger{recent: map[string]float64{}},
		rates: &gateRates{perWeek: map[string]float64{}, perFive: map[string]float64{}, ready: map[string]bool{}, changes: map[string]rateChange{}},
		store: &gateStore{}, controls: &gateControls{modes: map[string]string{}}, feed: &gateFeed{},
		disabled: map[string]bool{},
	}
	b.block.Enforce, b.block.Keys = config.KeyBudgetEnforceOn, keys
	for _, key := range keys {
		b.controls.modes[key.Name] = key.Mode
	}
	return b.restart()
}

func (b *gateBench) restart() *gateBench {
	enabled := func(authID string) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.brokenBy != nil {
			panic(b.brokenBy)
		}
		return !b.disabled[authID]
	}
	if earlierUseIsReadAtOnce := len(b.ledger.uses) > 0; earlierUseIsReadAtOnce {
		b.ledger.merges++
	}
	rates := Rates(b.rates)
	if b.learning != nil {
		rates = b.learning.book
	}
	b.gate = NewGate(&b.block, Deps{Enabled: enabled}, Neighbours{Ledger: b.ledger, Rates: rates, Store: b.store, Feed: b.feed})
	b.gate.SetControls(b.controls)
	return b
}

func (b *gateBench) disable(authID string, disabled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.disabled[authID] = disabled
}

type gateLogin struct {
	id, provider string
	used         float64
	resets       time.Time
	free         int
	freeUnread   bool
	rate         float64
	fiveUsed     float64
	fiveResets   time.Time
	fiveRate     float64
}

func (l gateLogin) index() string { return "index-" + l.id }

func (l gateLogin) levels(now time.Time) LoginLevels {
	login := LoginLevels{
		AuthID: l.id, Index: l.index(), Provider: l.provider, Masked: "m…@example.com", ReadAt: now,
		Levels: []Level{{Window: Window7d, Used: l.used, ResetsAt: l.resets}}, FreeResets: l.free, FreeResetsKnown: !l.freeUnread,
	}
	if !l.fiveResets.IsZero() {
		login.Levels = append(login.Levels, Level{Window: Window5h, Used: l.fiveUsed, ResetsAt: l.fiveResets})
	}
	return login
}

func (b *gateBench) read(now time.Time, logins ...gateLogin) {
	levels := make([]LoginLevels, 0, len(logins))
	for _, l := range logins {
		login := l.levels(now)
		b.rates.mu.Lock()
		if l.rate > 0 {
			b.rates.perWeek[login.Index] = l.rate
		} else {
			delete(b.rates.perWeek, login.Index)
		}
		if l.fiveRate > 0 {
			b.rates.perFive[login.Index] = l.fiveRate
		} else {
			delete(b.rates.perFive, login.Index)
		}
		b.rates.mu.Unlock()
		levels = append(levels, login)
	}
	b.gate.SetLevels(levels)
}

func (b *gateBench) setPot(provider string, usd float64, now time.Time) {
	b.gate.read(provider, now)
	b.gate.mu.Lock()
	b.gate.provider(provider).pot.USD = usd
	b.gate.mu.Unlock()
	b.gate.write(provider, now)
}

func (b *gateBench) serves(key, provider string, now time.Time) (view auth.View, reason string) {
	view, denied := b.gate.Admit(key, "made-up", []string{provider}, now)
	if denied != nil {
		return view, denied.Reason
	}
	return view, ""
}

func (b *gateBench) withheld(key, provider string, now time.Time) []string {
	view, _ := b.gate.Admit(key, "made-up", []string{provider}, now)
	defer view.End()
	ids := make([]string, 0, len(view.Withheld))
	for id := range view.Withheld {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func gateKey(name, mode string, guarantees ...any) config.KeyBudgetKey {
	key := config.KeyBudgetKey{Name: name, Mode: mode}
	for i := 0; i < len(guarantees); i += 3 {
		if key.Guarantee == nil {
			key.Guarantee = map[string]config.KeyBudgetGuarantee{}
		}
		key.Guarantee[guarantees[i].(string)] = config.KeyBudgetGuarantee{USDPerDay: guarantees[i+1].(float64), USDPerWeek: guarantees[i+2].(float64)}
	}
	return key
}

func atUTC(t testing.TB, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
