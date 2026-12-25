package keybudget

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

type Rates interface {
	Observe(levels []LoginLevels, ledger Ledger, now time.Time)
	PerPercent(index, window string) (usd float64, known bool)
	Check(provider string) CheckState
	OutsideUse(index string) int
	ChangeAhead(provider string, now time.Time) (at time.Time, usdPerPercentAfter float64, ahead bool)
}

type CheckState struct {
	Blocks           int
	Good             int
	Needed           int
	Ready            bool
	Margin           float64
	MarginThatPasses float64
	OutsideUse       int
	FailingSince     time.Time
	Jump             RateJump
}

type RateJump struct {
	FromUSD float64   `json:"from_usd"`
	ToUSD   float64   `json:"to_usd"`
	Since   time.Time `json:"since"`
}

type NoRates struct{}

var _ Rates = NoRates{}

func (NoRates) Observe([]LoginLevels, Ledger, time.Time)  {}
func (NoRates) PerPercent(string, string) (float64, bool) { return 0, false }
func (NoRates) Check(string) CheckState                   { return CheckState{} }
func (NoRates) OutsideUse(string) int                     { return 0 }
func (NoRates) ChangeAhead(string, time.Time) (time.Time, float64, bool) {
	return time.Time{}, 0, false
}

const (
	blockPoints          = 10
	checkBlocks          = 10
	checkNeeded          = 9
	learnFor             = 7 * 24 * time.Hour
	blocksAlwaysKept     = 2
	gapPoints            = 3
	gapShareOfExpected   = 1.0 / 3
	resetFall            = 3
	resetMoved           = 10 * time.Minute
	maxReadingAge        = 10 * time.Minute
	staleAfter           = time.Hour
	callsAreBookedWithin = time.Hour
	ledgerLossUSD        = 0.01
	forgetUnreadAfter    = 35 * 24 * time.Hour

	defaultMargin = 1.5
	ratesVersion  = 1
	ratesPrefix   = "ready:"
)

var startUSDPerWeekPercent = map[string]float64{"claude": 28}

type RateSettings struct {
	Margin func() float64
	Prices func() string
	Since  func(provider string) time.Time
	Now    func() time.Time
}

type RateBook struct {
	store    Store
	feed     Feed
	enabled  func(authID string) bool
	settings RateSettings

	mu        sync.Mutex
	providers map[string]*providerRates
	off       map[string]bool
	switched  map[string]time.Time
	allCutAt  time.Time

	view atomic.Pointer[rateView]
}

var _ Rates = (*RateBook)(nil)

type rateView struct {
	rates   map[rateKey]shownRate
	checks  map[string]providerRates
	outside map[string]int
	since   map[string]time.Time
}

type shownRate struct {
	provider string
	usd      float64
	known    bool
}

type rateKey struct{ index, window string }

type providerRates struct {
	V            int                               `json:"v"`
	Ready        bool                              `json:"ready"`
	Since        time.Time                         `json:"since,omitzero"`
	FailingSince time.Time                         `json:"failing_since,omitzero"`
	Jump         RateJump                          `json:"rate_jump,omitzero"`
	ToldSince    time.Time                         `json:"rate_jump_told,omitzero"`
	Blocks       []judged                          `json:"blocks"`
	Windows      map[string]map[string]*windowRate `json:"windows"`
}

type judged struct {
	At        time.Time `json:"at,omitzero"`
	Moved     float64   `json:"moved"`
	Predicted float64   `json:"predicted"`
	USD       float64   `json:"usd,omitzero"`
	Outside   bool      `json:"outside,omitzero"`
	Known     float64   `json:"known_since_told,omitzero"`
}

func (j judged) marginNeeded() float64 {
	if j.Predicted <= 0 || j.Moved <= 0 {
		return math.Inf(1)
	}
	return max(j.Moved/j.Predicted, j.Predicted/j.Moved)
}

func (j judged) within(margin float64) bool { return j.marginNeeded() <= margin+1e-9 }

type windowRate struct {
	Learned []lesson    `json:"learned"`
	Outside []time.Time `json:"outside,omitempty"`
	Open    *block      `json:"open"`
	SeenAt  time.Time   `json:"seen_at"`
	After   time.Time   `json:"after,omitzero"`
}

type lesson struct {
	From   time.Time `json:"from,omitzero"`
	At     time.Time `json:"at"`
	Points float64   `json:"points"`
	USD    float64   `json:"usd"`
	IsNews bool      `json:"is_news,omitzero"`
}

type block struct {
	From     time.Time `json:"from,omitzero"`
	Since    time.Time `json:"since"`
	FromUsed float64   `json:"from_used"`
	FromUSD  float64   `json:"from_usd"`
	ReadAt   time.Time `json:"read_at"`
	Used     float64   `json:"used"`
	USD      float64   `json:"usd"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
	Prices   string    `json:"prices,omitempty"`

	ThinnestJumpUSDPerPoint *float64 `json:"thinnest_jump,omitempty"`
}

func NewRateBook(deps Deps, neighbours Neighbours, settings RateSettings) *RateBook {
	b := &RateBook{
		store: neighbours.OrNone().Store, feed: neighbours.OrNone().Feed, enabled: deps.Enabled, settings: settings,
		providers: map[string]*providerRates{}, off: map[string]bool{}, switched: map[string]time.Time{},
	}
	for _, provider := range []string{"claude", "codex"} {
		_, _ = b.provider(provider)
	}
	b.publish()
	return b
}

func (b *RateBook) provider(name string) (*providerRates, error) {
	if known := b.providers[name]; known != nil {
		return known, nil
	}
	kept := &providerRates{}
	found, errLoad := b.store.Load(ratesPrefix+name, kept)
	switch {
	case errors.Is(errLoad, errUnreadableValue):
		log.Warnf("key budgets: the learned rates of %s can't be read, starting over: %v", name, errLoad)
		kept = &providerRates{}
	case errLoad != nil:
		return nil, errLoad
	case !found || kept.V != ratesVersion:
		kept = &providerRates{}
	}
	kept.V = ratesVersion
	if kept.Windows == nil {
		kept.Windows = map[string]map[string]*windowRate{}
	}
	for index, windows := range kept.Windows {
		cutAt := b.allCutAt
		if at := b.switched[index]; at.After(cutAt) {
			cutAt = at
		}
		for _, w := range windows {
			if cutAt.After(w.After) {
				w.interrupt(cutAt)
			}
			if w.Open != nil && w.Open.From.IsZero() {
				w.Open.From = w.Open.Since
			}
		}
	}
	if kept.Jump != (RateJump{}) {
		b.feed.Add(jumpSeen(name, kept.Jump))
	}
	b.providers[name] = kept
	return kept, nil
}

func (b *RateBook) Observe(levels []LoginLevels, ledger Ledger, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	exactly := now
	now = now.UTC().Truncate(time.Second)
	prices := b.settings.Prices()
	margin := b.marginNow()
	changed := map[string]bool{}
	for _, login := range levels {
		if len(login.Levels) == 0 {
			continue
		}
		off := b.enabled != nil && !b.enabled(login.AuthID)
		if off {
			b.off[login.Index], b.switched[login.Index] = true, exactly
		}
		p, errLoad := b.provider(login.Provider)
		if errLoad != nil {
			log.Warnf("key budgets: %s teaches nothing until its learned rates can be read: %v", login.Provider, errLoad)
			continue
		}
		if p.startOver(b.inForceSince(login.Provider, now)) {
			changed[login.Provider] = true
		}
		windows := p.Windows[login.Index]
		if windows == nil {
			windows = map[string]*windowRate{}
			p.Windows[login.Index] = windows
		}
		for _, level := range login.Levels {
			w := windows[level.Window]
			if w == nil {
				w = &windowRate{SeenAt: now}
				windows[level.Window] = w
			}
			if off {
				w.interrupt(exactly)
				changed[login.Provider] = true
				continue
			}
			if login.ReadAt.Before(p.Since) {
				continue
			}
			rate, known := p.rate(login.Provider, login.Index, level.Window)
			knownSinceTold, _ := perPoint(knowledgeFrom(p.ToldSince, w.Learned))
			result, read := w.read(login, level, prices, ledger, now)
			if !read {
				continue
			}
			changed[login.Provider] = true
			if result != nil && known && level.Window == Window7d {
				block := result.judgedBy(rate, knownSinceTold)
				if !block.Outside {
					w.Learned[len(w.Learned)-1].IsNews = block.isNews(margin)
				}
				p.Blocks = append(p.Blocks, block)
				p.Blocks = slices.Clone(p.Blocks[max(0, len(p.Blocks)-checkBlocks):])
			}
		}
	}
	for name, p := range b.providers {
		if p.startOver(b.inForceSince(name, now)) {
			changed[name] = true
		}
		shown := p.Jump
		settled, expired := p.settle(margin, now), p.expire(now)
		isNew := p.seeJump(margin)
		if settled || expired || changed[name] || p.Jump != shown {
			b.save(name, p)
		}
		if isNew {
			b.feed.Add(jumpSeen(name, p.Jump))
		}
	}
	b.publish()
}

func (b *RateBook) Switched(index string, on bool, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if on && !b.off[index] {
		return
	}
	if on {
		delete(b.off, index)
	} else {
		b.off[index] = true
	}
	b.switched[index] = now
	for name, p := range b.providers {
		if windows := p.Windows[index]; len(windows) > 0 {
			for _, w := range windows {
				w.interrupt(now)
			}
			b.save(name, p)
		}
	}
}

func (b *RateBook) Interrupt(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.allCutAt = now
	for name, p := range b.providers {
		if len(p.Windows) == 0 {
			continue
		}
		for _, windows := range p.Windows {
			for _, w := range windows {
				w.interrupt(now)
			}
		}
		b.save(name, p)
	}
}

func (w *windowRate) interrupt(now time.Time) { w.Open, w.After = nil, now.UTC() }

type closedBlock struct {
	at           time.Time
	moved, spent float64
	outside      bool
}

func (c closedBlock) judgedBy(rate, knownSinceTold float64) judged {
	return judged{
		At: c.at.UTC().Truncate(time.Second), Moved: c.moved, Predicted: c.spent / rate, USD: c.spent,
		Outside: c.outside, Known: knownSinceTold,
	}
}

func (w *windowRate) read(login LoginLevels, level Level, prices string, ledger Ledger, now time.Time) (closed *closedBlock, read bool) {
	if now.Sub(login.ReadAt) > maxReadingAge || !login.ReadAt.After(w.After) || (w.Open != nil && !login.ReadAt.After(w.Open.ReadAt)) {
		return nil, false
	}
	open := w.Open
	usd := 0.0
	if open != nil && open.Prices == prices && !open.cutBy(login, level) {
		usd = booked(ledger, login.Index, open.Since, now)
	} else {
		open = nil
	}
	if open == nil || usd < open.USD-ledgerLossUSD {
		w.open(login, level, prices, ledger, now)
		return nil, true
	}

	if points := level.Used - open.Used; points >= gapPoints {
		perPoint := (usd - open.USD) / points
		if open.ThinnestJumpUSDPerPoint == nil || perPoint < *open.ThinnestJumpUSDPerPoint {
			open.ThinnestJumpUSDPerPoint = &perPoint
		}
	}
	open.ReadAt, open.Used, open.USD, open.ResetsAt, w.SeenAt = login.ReadAt, level.Used, usd, level.ResetsAt, now
	moved, spent := open.Used-open.FromUsed, open.USD-open.FromUSD
	if moved < blockPoints {
		return nil, true
	}
	closed = &closedBlock{at: open.ReadAt, moved: moved, spent: spent, outside: w.usedOutside(open, moved, spent)}
	if closed.outside {
		w.Outside = append(w.Outside, open.From)
	} else {
		w.Learned = append(w.Learned, lesson{From: open.From, At: now, Points: moved, USD: spent})
	}
	w.open(login, level, prices, ledger, now)
	return closed, true
}

func (w *windowRate) usedOutside(open *block, moved, spent float64) bool {
	expected, known := perPoint(w.Learned)
	if !known {
		expected = spent / moved
	}
	least := expected * gapShareOfExpected
	jump := open.ThinnestJumpUSDPerPoint
	return spent <= 0 || spent/moved < least || (jump != nil && *jump < least)
}

func (w *windowRate) open(login LoginLevels, level Level, prices string, ledger Ledger, now time.Time) {
	since := now.Add(-callsAreBookedWithin).Truncate(time.Hour)
	usd := booked(ledger, login.Index, since, now)
	w.SeenAt = now
	w.Open = &block{
		From: login.ReadAt, Since: since, FromUsed: level.Used, FromUSD: usd,
		ReadAt: login.ReadAt, Used: level.Used, USD: usd, ResetsAt: level.ResetsAt, Prices: prices,
	}
}

func (o *block) cutBy(login LoginLevels, level Level) bool {
	return login.ReadAt.Sub(o.ReadAt) > staleAfter ||
		login.RefilledAt.After(o.ReadAt) ||
		o.Used-level.Used >= resetFall ||
		(!o.ResetsAt.IsZero() && level.ResetsAt.Sub(o.ResetsAt).Abs() > resetMoved)
}

func booked(ledger Ledger, login string, since, now time.Time) float64 {
	return ledger.Sum(Filter{Login: login, Since: since}, now).MeterUSD
}

func (p *providerRates) rate(provider, index, window string) (usd float64, known bool) {
	if w := p.Windows[index][window]; w != nil {
		if usd, known = perPoint(w.Learned); known {
			return usd, true
		}
	}
	if window != Window7d {
		return 0, false
	}
	if usd, known = perPoint(p.learnedByAll(window)); known {
		return usd, true
	}
	start := startUSDPerWeekPercent[provider]
	return start, start > 0
}

func (p *providerRates) learnedByAll(window string) (lessons []lesson) {
	for _, index := range slices.Sorted(maps.Keys(p.Windows)) {
		if w := p.Windows[index][window]; w != nil {
			lessons = append(lessons, w.Learned...)
		}
	}
	return lessons
}

func knowledgeFrom(since time.Time, lessons []lesson) (knowledge []lesson) {
	for _, taught := range lessons {
		if !taught.IsNews && !taught.From.Before(since) {
			knowledge = append(knowledge, taught)
		}
	}
	return knowledge
}

func perPoint(lessons []lesson) (usd float64, known bool) {
	var points float64
	for _, taught := range lessons {
		points += taught.Points
		usd += taught.USD
	}
	if points <= 0 || usd <= 0 {
		return 0, false
	}
	return usd / points, true
}

func (p *providerRates) startOver(since time.Time) (startedOver bool) {
	if !since.After(p.Since) {
		return false
	}
	*p = providerRates{V: p.V, Ready: p.Ready, Since: since, Windows: p.Windows}
	for _, windows := range p.Windows {
		for _, w := range windows {
			w.Learned = slices.DeleteFunc(w.Learned, func(l lesson) bool { return l.From.Before(since) })
			for i := range w.Learned {
				w.Learned[i].IsNews = false
			}
			w.Outside = slices.DeleteFunc(w.Outside, func(at time.Time) bool { return at.Before(since) })
			if w.Open != nil && w.Open.From.Before(since) {
				w.Open = nil
			}
		}
	}
	return true
}

func (b *RateBook) inForceSince(provider string, now time.Time) time.Time {
	if since := b.changesAt(provider); !since.After(now) {
		return since
	}
	return time.Time{}
}

func (b *RateBook) changesAt(provider string) time.Time {
	if b.settings.Since == nil {
		return time.Time{}
	}
	return b.settings.Since(provider)
}

func (p *providerRates) settle(margin float64, now time.Time) (changed bool) {
	ready, failingSince := p.Ready, p.FailingSince
	passed := good(p.Blocks, margin)
	passes := passed >= checkNeeded && len(p.Blocks) == checkBlocks
	fails := len(p.Blocks)-passed > checkBlocks-checkNeeded
	p.Ready = p.Ready || passes
	switch {
	case !fails:
		p.FailingSince, p.Jump = time.Time{}, RateJump{}
	case p.Ready && p.FailingSince.IsZero():
		p.FailingSince = now
	}
	return p.Ready != ready || !p.FailingSince.Equal(failingSince)
}

func good(blocks []judged, margin float64) (count int) {
	for _, block := range blocks {
		if block.within(margin) {
			count++
		}
	}
	return count
}

func (p *providerRates) seeJump(margin float64) (isNew bool) {
	jump, seen := jumpOf(p.Blocks, p.ToldSince, margin)
	if !seen || p.FailingSince.IsZero() {
		return false
	}
	p.Jump, p.ToldSince = jump, jump.Since
	return true
}

func (j judged) isNews(margin float64) bool {
	return j.Known > 0 && !j.within(margin) && !withinFactor(j.USD/j.Moved, j.Known, margin)
}

func jumpOf(blocks []judged, told time.Time, margin float64) (jump RateJump, seen bool) {
	var news []judged
	for _, block := range blocks {
		if block.At.After(told) && block.isNews(margin) {
			news = append(news, block)
		}
	}
	if len(news) < 2 {
		return RateJump{}, false
	}
	slices.SortStableFunc(news, func(a, b judged) int { return a.At.Compare(b.At) })
	first, last := news[len(news)-2], news[len(news)-1]
	if first.Outside || last.Outside {
		return RateJump{}, false
	}
	if !withinFactor(first.USD/first.Moved/first.Known, last.USD/last.Moved/last.Known, margin) {
		return RateJump{}, false
	}
	moved := first.Moved + last.Moved
	return RateJump{FromUSD: (first.Known*first.Moved + last.Known*last.Moved) / moved, ToUSD: (first.USD + last.USD) / moved, Since: last.At}, true
}

func withinFactor(a, b, margin float64) bool { return a > 0 && b > 0 && max(a/b, b/a) <= margin+1e-9 }

func jumpSeen(provider string, jump RateJump) Event {
	return Event{
		ID: fmt.Sprintf("rate-jump-%s-%d", provider, jump.Since.Unix()), At: jump.Since, Kind: EventRateJump, Provider: provider,
		Detail: map[string]any{"from_usd": jump.FromUSD, "to_usd": jump.ToUSD, "since": jump.Since},
	}
}

func (p *providerRates) expire(now time.Time) (changed bool) {
	for index, windows := range p.Windows {
		for window, w := range windows {
			if now.Sub(w.SeenAt) > forgetUnreadAfter {
				delete(windows, window)
				changed = true
				continue
			}
			old := 0
			for len(w.Learned)-old > blocksAlwaysKept && now.Sub(w.Learned[old].At) > learnFor {
				old++
			}
			if old > 0 {
				w.Learned = slices.Clone(w.Learned[old:])
				changed = true
			}
			for len(w.Outside) > 0 && now.Sub(w.Outside[0]) > learnFor {
				w.Outside = slices.Clone(w.Outside[1:])
				changed = true
			}
		}
		if len(windows) == 0 {
			delete(p.Windows, index)
		}
	}
	return changed
}

func (b *RateBook) save(name string, p *providerRates) {
	value, errMarshal := json.Marshal(p)
	if errMarshal != nil {
		log.Warnf("key budgets: the learned rates of %s can't be kept: %v", name, errMarshal)
		return
	}
	b.store.Save(ratesPrefix+name, json.RawMessage(value), 0)
}

func (b *RateBook) publish() {
	view := &rateView{rates: map[rateKey]shownRate{}, checks: map[string]providerRates{}, outside: map[string]int{}, since: map[string]time.Time{}}
	for name, p := range b.providers {
		view.since[name] = p.Since
		view.checks[name] = providerRates{Ready: p.Ready, FailingSince: p.FailingSince, Jump: p.Jump, Blocks: slices.Clone(p.Blocks)}
		for index, windows := range p.Windows {
			for window, w := range windows {
				if window == Window7d {
					view.outside[index] = len(w.Outside)
				}
				usd, known := p.rate(name, index, window)
				view.rates[rateKey{index, window}] = shownRate{provider: name, usd: usd, known: known}
			}
		}
	}
	b.view.Store(view)
}

func (b *RateBook) marginNow() float64 {
	if b.settings.Margin != nil {
		if margin := b.settings.Margin(); margin >= 1 {
			return margin
		}
	}
	return defaultMargin
}

func (b *RateBook) PerPercent(index, window string) (usd float64, known bool) {
	view := b.view.Load()
	shown := view.rates[rateKey{index, window}]
	if !b.startsOver(view, shown.provider) {
		return shown.usd, shown.known
	}
	if window != Window7d {
		return 0, false
	}
	start := startUSDPerWeekPercent[shown.provider]
	return start, start > 0
}

func (b *RateBook) startsOver(view *rateView, provider string) bool {
	return b.inForceSince(provider, b.settings.Now()).After(view.since[provider])
}

func (b *RateBook) OutsideUse(index string) int {
	view := b.view.Load()
	if b.startsOver(view, view.rates[rateKey{index, Window7d}].provider) {
		return 0
	}
	return view.outside[index]
}

func (b *RateBook) ChangeAhead(provider string, now time.Time) (at time.Time, usdPerPercentAfter float64, ahead bool) {
	at, usdPerPercentAfter = b.changesAt(provider), startUSDPerWeekPercent[provider]
	if !at.After(now) || usdPerPercentAfter <= 0 {
		return time.Time{}, 0, false
	}
	return at, usdPerPercentAfter, true
}

func (b *RateBook) Check(provider string) CheckState {
	view, margin := b.view.Load(), b.marginNow()
	p := view.checks[provider]
	if b.startsOver(view, provider) {
		p = providerRates{Ready: p.Ready}
	}
	state := CheckState{
		Blocks: len(p.Blocks), Good: good(p.Blocks, margin), Needed: checkNeeded,
		Ready: p.Ready, Margin: margin, FailingSince: p.FailingSince, Jump: p.Jump,
	}
	for _, block := range p.Blocks {
		if block.Outside {
			state.OutsideUse++
		}
	}
	if len(p.Blocks) == checkBlocks {
		misses := make([]float64, 0, checkBlocks)
		for _, block := range p.Blocks {
			misses = append(misses, block.marginNeeded())
		}
		slices.Sort(misses)
		if passing := misses[checkNeeded-1]; !math.IsInf(passing, 0) {
			state.MarginThatPasses = passing
		}
	}
	return state
}
