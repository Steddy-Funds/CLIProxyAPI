package keybudget

import (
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
}

type NoRates struct{}

var _ Rates = NoRates{}

func (NoRates) Observe([]LoginLevels, Ledger, time.Time)  {}
func (NoRates) PerPercent(string, string) (float64, bool) { return 0, false }
func (NoRates) Check(string) CheckState                   { return CheckState{} }
func (NoRates) OutsideUse(string) int                     { return 0 }

const (
	blockPoints            = 10
	checkBlocks            = 10
	checkNeeded            = 9
	learnFor               = 7 * 24 * time.Hour
	startWorthPoints       = 20
	blocksKeptWithoutStart = 2
	gapPoints              = 3
	gapShareOfExpected     = 1.0 / 3
	resetFall              = 3
	resetMoved             = 10 * time.Minute
	maxReadingAge          = 10 * time.Minute
	staleAfter             = time.Hour
	callsAreBookedWithin   = time.Hour
	ledgerLossUSD          = 0.01
	forgetUnreadAfter      = 35 * 24 * time.Hour

	defaultMargin = 1.5
	ratesVersion  = 1
	ratesPrefix   = "ready:"
)

var startUSDPerWeekPercent = map[string]float64{"claude": 15}

type RateBook struct {
	store   Store
	enabled func(authID string) bool
	margin  func() float64

	mu        sync.Mutex
	providers map[string]*providerRates

	view atomic.Pointer[rateView]
}

var _ Rates = (*RateBook)(nil)

type rateView struct {
	rates   map[rateKey]float64
	checks  map[string]providerRates
	outside map[string]int
}

type rateKey struct{ index, window string }

type providerRates struct {
	V            int                               `json:"v"`
	Ready        bool                              `json:"ready"`
	FailingSince time.Time                         `json:"failing_since,omitzero"`
	Blocks       []judged                          `json:"blocks"`
	Windows      map[string]map[string]*windowRate `json:"windows"`
}

type judged struct {
	Moved     float64 `json:"moved"`
	Predicted float64 `json:"predicted"`
	Outside   bool    `json:"outside,omitzero"`
}

func (j judged) marginNeeded() float64 {
	if j.Predicted <= 0 || j.Moved <= 0 {
		return math.Inf(1)
	}
	return max(j.Moved/j.Predicted, j.Predicted/j.Moved)
}

type windowRate struct {
	Learned []lesson    `json:"learned"`
	Outside []time.Time `json:"outside,omitempty"`
	Open    *block      `json:"open"`
	SeenAt  time.Time   `json:"seen_at"`
}

type lesson struct {
	At     time.Time `json:"at"`
	Points float64   `json:"points"`
	USD    float64   `json:"usd"`
}

type block struct {
	Since     time.Time `json:"since"`
	FromUsed  float64   `json:"from_used"`
	FromUSD   float64   `json:"from_usd"`
	ReadAt    time.Time `json:"read_at"`
	Used      float64   `json:"used"`
	USD       float64   `json:"usd"`
	ResetsAt  time.Time `json:"resets_at,omitzero"`
	GapPoints float64   `json:"gap_points"`
	GapUSD    float64   `json:"gap_usd"`
}

func NewRateBook(deps Deps, neighbours Neighbours, margin func() float64) *RateBook {
	b := &RateBook{store: neighbours.OrNone().Store, enabled: deps.Enabled, margin: margin, providers: map[string]*providerRates{}}
	for _, provider := range []string{"claude", "codex"} {
		b.provider(provider)
	}
	b.publish()
	return b
}

func (b *RateBook) provider(name string) *providerRates {
	if known := b.providers[name]; known != nil {
		return known
	}
	kept := &providerRates{}
	if found, errLoad := b.store.Load(ratesPrefix+name, kept); errLoad != nil {
		log.Warnf("key budgets: the learned rates of %s can't be read, starting over: %v", name, errLoad)
		kept = &providerRates{}
	} else if !found || kept.V != ratesVersion {
		kept = &providerRates{}
	}
	kept.V = ratesVersion
	if kept.Windows == nil {
		kept.Windows = map[string]map[string]*windowRate{}
	}
	b.providers[name] = kept
	return kept
}

func (b *RateBook) Observe(levels []LoginLevels, ledger Ledger, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now = now.UTC().Truncate(time.Second)
	changed := map[string]bool{}
	for _, login := range levels {
		if len(login.Levels) == 0 {
			continue
		}
		p := b.provider(login.Provider)
		windows := p.Windows[login.Index]
		if windows == nil {
			windows = map[string]*windowRate{}
			p.Windows[login.Index] = windows
		}
		off := b.enabled != nil && !b.enabled(login.AuthID)
		for _, level := range login.Levels {
			w := windows[level.Window]
			if w == nil {
				w = &windowRate{SeenAt: now}
				windows[level.Window] = w
			}
			if off {
				changed[login.Provider] = changed[login.Provider] || w.Open != nil
				w.Open = nil
				continue
			}
			start := 0.0
			if level.Window == Window7d {
				start = startUSDPerWeekPercent[login.Provider]
			}
			result, read := w.read(login, level, start, ledger, now)
			if !read {
				continue
			}
			changed[login.Provider] = true
			if result != nil && level.Window == Window7d {
				p.Blocks = append(p.Blocks, *result)
				p.Blocks = slices.Clone(p.Blocks[max(0, len(p.Blocks)-checkBlocks):])
			}
		}
	}
	for name, p := range b.providers {
		if p.settle(b.marginNow(), now) || p.expire(name, now) || changed[name] {
			b.save(name, p)
		}
	}
	b.publish()
}

func (b *RateBook) Disabled(index string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, p := range b.providers {
		dropped := false
		for _, w := range p.Windows[index] {
			dropped = dropped || w.Open != nil
			w.Open = nil
		}
		if dropped {
			b.save(name, p)
		}
	}
}

func (w *windowRate) read(login LoginLevels, level Level, start float64, ledger Ledger, now time.Time) (result *judged, read bool) {
	if now.Sub(login.ReadAt) > maxReadingAge || (w.Open != nil && !login.ReadAt.After(w.Open.ReadAt)) {
		return nil, false
	}
	open := w.Open
	usd := 0.0
	if open != nil && !open.cutBy(login, level) {
		usd = booked(ledger, login.Index, open.Since, now)
	} else {
		open = nil
	}
	if open == nil || usd < open.USD-ledgerLossUSD {
		w.open(login, level, ledger, now)
		return nil, true
	}

	rate, known := w.rate(start)
	points, dollars := level.Used-open.Used, usd-open.USD
	if known && points >= gapPoints && dollars < points*rate*gapShareOfExpected {
		open.GapPoints += points
		open.GapUSD += dollars
	}
	open.ReadAt, open.Used, open.USD, open.ResetsAt, w.SeenAt = login.ReadAt, level.Used, usd, level.ResetsAt, now
	moved, spent := open.Used-open.FromUsed, open.USD-open.FromUSD
	if moved < blockPoints {
		return nil, true
	}
	if known {
		result = &judged{Moved: moved, Predicted: spent / rate, Outside: open.GapPoints > 0}
	}
	if open.GapPoints > 0 {
		w.Outside = append(w.Outside, now)
	}
	if points, dollars = moved-open.GapPoints, spent-open.GapUSD; points > 0 && dollars > 0 {
		w.Learned = append(w.Learned, lesson{At: now, Points: points, USD: dollars})
	}
	w.open(login, level, ledger, now)
	return result, true
}

func (w *windowRate) open(login LoginLevels, level Level, ledger Ledger, now time.Time) {
	since := now.Add(-callsAreBookedWithin).Truncate(time.Hour)
	usd := booked(ledger, login.Index, since, now)
	w.SeenAt = now
	w.Open = &block{
		Since: since, FromUsed: level.Used, FromUSD: usd,
		ReadAt: login.ReadAt, Used: level.Used, USD: usd, ResetsAt: level.ResetsAt,
	}
}

func (o *block) cutBy(login LoginLevels, level Level) bool {
	return login.ReadAt.Sub(o.ReadAt) > staleAfter ||
		login.RefilledAt.After(o.ReadAt) ||
		o.Used-level.Used >= resetFall ||
		(!o.ResetsAt.IsZero() && level.ResetsAt.Sub(o.ResetsAt).Abs() > resetMoved)
}

func booked(ledger Ledger, login string, since, now time.Time) float64 {
	return ledger.Sum(Filter{Login: login, Since: since}, now).USD
}

func (w *windowRate) rate(start float64) (usd float64, known bool) {
	var points float64
	if start > 0 {
		points, usd = startWorthPoints, startWorthPoints*start
	}
	for _, taught := range w.Learned {
		points += taught.Points
		usd += taught.USD
	}
	if points <= 0 || usd <= 0 {
		return 0, false
	}
	return usd / points, true
}

func (p *providerRates) settle(margin float64, now time.Time) (changed bool) {
	passes := good(p.Blocks, margin) >= checkNeeded && len(p.Blocks) == checkBlocks
	switch {
	case passes && (!p.Ready || !p.FailingSince.IsZero()):
		p.Ready, p.FailingSince = true, time.Time{}
	case !passes && p.Ready && p.FailingSince.IsZero():
		p.FailingSince = now
	default:
		return false
	}
	return true
}

func good(blocks []judged, margin float64) (count int) {
	for _, block := range blocks {
		if block.marginNeeded() <= margin+1e-9 {
			count++
		}
	}
	return count
}

func (p *providerRates) expire(provider string, now time.Time) (changed bool) {
	for index, windows := range p.Windows {
		for window, w := range windows {
			if now.Sub(w.SeenAt) > forgetUnreadAfter {
				delete(windows, window)
				changed = true
				continue
			}
			keep := blocksKeptWithoutStart
			if window == Window7d && startUSDPerWeekPercent[provider] > 0 {
				keep = 0
			}
			old := 0
			for len(w.Learned)-old > keep && now.Sub(w.Learned[old].At) > learnFor {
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
	view := &rateView{rates: map[rateKey]float64{}, checks: map[string]providerRates{}, outside: map[string]int{}}
	for name, p := range b.providers {
		view.checks[name] = providerRates{Ready: p.Ready, FailingSince: p.FailingSince, Blocks: slices.Clone(p.Blocks)}
		for index, windows := range p.Windows {
			for window, w := range windows {
				start := 0.0
				if window == Window7d {
					start = startUSDPerWeekPercent[name]
					view.outside[index] = len(w.Outside)
				}
				if usd, known := w.rate(start); known {
					view.rates[rateKey{index, window}] = usd
				}
			}
		}
	}
	b.view.Store(view)
}

func (b *RateBook) marginNow() float64 {
	if b.margin != nil {
		if margin := b.margin(); margin >= 1 {
			return margin
		}
	}
	return defaultMargin
}

func (b *RateBook) PerPercent(index, window string) (usd float64, known bool) {
	usd, known = b.view.Load().rates[rateKey{index, window}]
	return usd, known
}

func (b *RateBook) OutsideUse(index string) int { return b.view.Load().outside[index] }

func (b *RateBook) Check(provider string) CheckState {
	p, margin := b.view.Load().checks[provider], b.marginNow()
	state := CheckState{
		Blocks: len(p.Blocks), Good: good(p.Blocks, margin), Needed: checkNeeded,
		Ready: p.Ready, Margin: margin, FailingSince: p.FailingSince,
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
