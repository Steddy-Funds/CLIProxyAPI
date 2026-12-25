package keybudget

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	log "github.com/sirupsen/logrus"
)

const OtherKey = config.KeyBudgetOtherKey

type EntryKey struct {
	Hour     int64
	Key      string
	Provider string
	Login    string
	Model    string
	Band     uint8
	Tier     string
}

type Tokens struct {
	Calls        int64
	Uncached     int64
	CacheRead    int64
	CacheWrite5m int64
	CacheWrite1h int64
	Output       int64
	Unclassified int64
	WebSearches  int64
	Failed       int64
}

func (t *Tokens) add(more Tokens) {
	t.Calls += more.Calls
	t.Uncached += more.Uncached
	t.CacheRead += more.CacheRead
	t.CacheWrite5m += more.CacheWrite5m
	t.CacheWrite1h += more.CacheWrite1h
	t.Output += more.Output
	t.Unclassified += more.Unclassified
	t.WebSearches += more.WebSearches
	t.Failed += more.Failed
}

func (t Tokens) used() bool {
	return t != Tokens{Calls: t.Calls, Failed: t.Failed}
}

type Ledger interface {
	Add(EntryKey, Tokens)
	Sum(filter Filter, now time.Time) Spend
	Recent(key, provider string, now time.Time) float64
	Flush(context.Context) error
}

type Filter struct {
	Key, Provider, Login string
	Since, Until         time.Time
}

type Spend struct {
	Calls         int64
	Tokens        Tokens
	USD, MeterUSD float64
}

func (s *Spend) add(tokens Tokens, cost Cost) {
	s.Calls += tokens.Calls
	s.Tokens.add(tokens)
	s.USD += cost.USD
	s.MeterUSD += cost.MeterUSD
}

func (s *Spend) merge(more Spend) {
	s.add(more.Tokens, Cost{USD: more.USD, MeterUSD: more.MeterUSD})
}

type NoLedger struct{}

var _ Ledger = NoLedger{}

func (NoLedger) Add(EntryKey, Tokens)                     {}
func (NoLedger) Sum(Filter, time.Time) Spend              { return Spend{} }
func (NoLedger) Recent(string, string, time.Time) float64 { return 0 }
func (NoLedger) Flush(context.Context) error              { return nil }

const (
	hourSeconds = 3600
	keepHours   = 35 * 24
	keepFor     = keepHours * time.Hour
	recentCalls = 200
	weekLong    = 7 * 24 * time.Hour
	loadBatch   = 48
)

type line struct {
	key, provider, login, model string
	band                        uint8
	tier                        string
}

type spender struct{ key, provider, login string }

type hourBook struct {
	lines  map[line]Tokens
	spends map[spender]Spend
	dirty  bool
}

type Book struct {
	store *KV

	mu     sync.RWMutex
	prices *Prices
	hours  map[int64]*hourBook
	names  map[string]string
	models map[[2]string]int64
	recent map[[2]string]*recentCosts
	oldest int64

	flushing  sync.Mutex
	toLoad    []int64
	loaded    bool
	lost      int
	writtenTo kvstore.KVClient
}

var _ Ledger = (*Book)(nil)

func NewBook(store *KV, prices *Prices) *Book {
	return &Book{
		store:  store,
		prices: prices,
		hours:  map[int64]*hourBook{},
		names:  map[string]string{},
		models: map[[2]string]int64{},
		recent: map[[2]string]*recentCosts{},
	}
}

func hourOf(t time.Time) int64 { return t.Unix() - t.Unix()%hourSeconds }

func (b *Book) Add(entry EntryKey, tokens Tokens) {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, cost := b.add(entry, tokens, true)
	if tokens.Calls > 0 && tokens.used() {
		who := [2]string{at.key, at.provider}
		costs := b.recent[who]
		if costs == nil {
			costs = &recentCosts{}
			b.recent[who] = costs
		}
		costs.add(recentCall{line: at, tokens: tokens, meterUSD: cost.MeterUSD / float64(tokens.Calls)})
	}
}

func (b *Book) add(entry EntryKey, tokens Tokens, dirty bool) (line, Cost) {
	entry.Hour -= entry.Hour % hourSeconds
	if entry.Hour < b.oldest {
		return line{}, Cost{}
	}
	at := line{
		key:      b.name(entry.Key),
		provider: b.name(entry.Provider),
		login:    b.name(entry.Login),
		model:    b.name(entry.Model),
		band:     entry.Band,
		tier:     b.name(entry.Tier),
	}
	hour := b.hours[entry.Hour]
	if hour == nil {
		hour = &hourBook{lines: map[line]Tokens{}, spends: map[spender]Spend{}}
		b.hours[entry.Hour] = hour
	}
	sum := hour.lines[at]
	sum.add(tokens)
	hour.lines[at] = sum
	hour.dirty = hour.dirty || dirty

	cost := b.prices.Cost(at.provider, at.model, at.band, at.tier, tokens)
	who := spender{at.key, at.provider, at.login}
	spend := hour.spends[who]
	spend.add(tokens, cost)
	hour.spends[who] = spend

	used := [2]string{at.provider, at.model}
	b.models[used] = max(b.models[used], entry.Hour)
	return at, cost
}

func (b *Book) name(text string) string {
	if kept, ok := b.names[text]; ok {
		return kept
	}
	text = strings.Clone(text)
	b.names[text] = text
	return text
}

func (b *Book) SetPrices(prices *Prices) {
	b.mu.Lock()
	b.prices = prices
	hours := make([]int64, 0, len(b.hours))
	for hour := range b.hours {
		hours = append(hours, hour)
	}
	for _, costs := range b.recent {
		costs.reprice(prices)
	}
	b.mu.Unlock()
	for _, at := range hours {
		b.reprice(at)
	}
}

func (b *Book) PricesAt() time.Time {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.prices.ReadAt()
}

func (b *Book) reprice(at int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	hour := b.hours[at]
	if hour == nil {
		return
	}
	spends := make(map[spender]Spend, len(hour.spends))
	for entry, tokens := range hour.lines {
		who := spender{entry.key, entry.provider, entry.login}
		spend := spends[who]
		spend.add(tokens, b.prices.Cost(entry.provider, entry.model, entry.band, entry.tier, tokens))
		spends[who] = spend
	}
	hour.spends = spends
}

func (b *Book) each(since, until time.Time, visit func(spender, Spend)) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	from, to := b.oldest, until.Unix()
	if !since.IsZero() {
		from = max(from, hourOf(since))
	}
	if span := (to - from) / hourSeconds; span >= 0 && span < int64(len(b.hours)) {
		if rest := from % hourSeconds; rest != 0 {
			from += hourSeconds - rest
		}
		for at := from; at < to; at += hourSeconds {
			if hour := b.hours[at]; hour != nil {
				for who, spend := range hour.spends {
					visit(who, spend)
				}
			}
		}
		return
	}
	for at, hour := range b.hours {
		if at < from || at >= to {
			continue
		}
		for who, spend := range hour.spends {
			visit(who, spend)
		}
	}
}

func (b *Book) Sum(filter Filter, now time.Time) Spend {
	until := filter.Until
	if until.IsZero() {
		until = now.Add(time.Second)
	}
	var sum Spend
	b.each(filter.Since, until, func(who spender, spend Spend) {
		if filter.Key != "" && filter.Key != who.key ||
			filter.Provider != "" && filter.Provider != who.provider ||
			filter.Login != "" && filter.Login != who.login {
			return
		}
		sum.merge(spend)
	})
	return sum
}

func (b *Book) ByKey(since, now time.Time) map[string]map[string]Spend {
	sums := map[string]map[string]Spend{}
	b.each(since, now.Add(time.Second), func(who spender, spend Spend) {
		providers := sums[who.key]
		if providers == nil {
			providers = map[string]Spend{}
			sums[who.key] = providers
		}
		sum := providers[who.provider]
		sum.merge(spend)
		providers[who.provider] = sum
	})
	return sums
}

func (b *Book) Unpriced(since time.Time) []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	models := []string{}
	for used, hour := range b.models {
		if hour >= hourOf(since) && !b.prices.Known(used[0], used[1]) {
			models = append(models, used[1])
		}
	}
	slices.Sort(models)
	return slices.Compact(models)
}

func (b *Book) Recent(key, provider string, now time.Time) float64 {
	b.mu.RLock()
	costs := b.recent[[2]string{key, provider}]
	var meterUSD float64
	if costs != nil {
		meterUSD = costs.p90
	}
	b.mu.RUnlock()
	if costs != nil {
		return meterUSD
	}
	week := b.Sum(Filter{Key: key, Provider: provider, Since: now.Add(-weekLong)}, now)
	if calls := week.Calls - week.Tokens.Failed; calls > 0 {
		return week.MeterUSD / float64(calls)
	}
	return 0
}

type recentCall struct {
	line     line
	tokens   Tokens
	meterUSD float64
}

type recentCosts struct {
	calls []recentCall
	next  int
	p90   float64
}

func (c *recentCosts) add(call recentCall) {
	if len(c.calls) < recentCalls {
		c.calls = append(c.calls, call)
	} else {
		c.calls[c.next] = call
		c.next = (c.next + 1) % recentCalls
	}
	c.rank()
}

func (c *recentCosts) reprice(prices *Prices) {
	for i := range c.calls {
		call := &c.calls[i]
		at := call.line
		call.meterUSD = prices.Cost(at.provider, at.model, at.band, at.tier, call.tokens).MeterUSD / float64(call.tokens.Calls)
	}
	c.rank()
}

func (c *recentCosts) rank() {
	sorted := make([]float64, len(c.calls))
	for i := range c.calls {
		sorted[i] = c.calls[i].meterUSD
	}
	slices.Sort(sorted)
	c.p90 = sorted[(len(sorted)*9-1)/10]
}

type storedLine struct {
	Key          string `json:"k"`
	Provider     string `json:"p"`
	Login        string `json:"l,omitempty"`
	Model        string `json:"m"`
	Band         uint8  `json:"b,omitempty"`
	Tier         string `json:"t,omitempty"`
	Calls        int64  `json:"n,omitempty"`
	Failed       int64  `json:"f,omitempty"`
	Uncached     int64  `json:"in,omitempty"`
	CacheRead    int64  `json:"cr,omitempty"`
	CacheWrite5m int64  `json:"w5,omitempty"`
	CacheWrite1h int64  `json:"w1,omitempty"`
	Output       int64  `json:"out,omitempty"`
	Unclassified int64  `json:"un,omitempty"`
	WebSearches  int64  `json:"ws,omitempty"`
}

func hourKey(hour int64) string { return fmt.Sprintf("hour:%d", hour) }

func (b *Book) Loaded() (loaded bool, lost int) {
	b.flushing.Lock()
	defer b.flushing.Unlock()
	return b.loaded, b.lost
}

func (b *Book) Load(ctx context.Context, now time.Time) error {
	b.flushing.Lock()
	defer b.flushing.Unlock()
	return b.load(ctx, now)
}

func (b *Book) load(ctx context.Context, now time.Time) error {
	if b.loaded {
		return nil
	}
	if b.toLoad == nil {
		for hour, i := hourOf(now), 0; i <= keepHours; i++ {
			b.toLoad = append(b.toLoad, hour-int64(i)*hourSeconds)
		}
	}
	for len(b.toLoad) > 0 {
		batch := b.toLoad[:min(loadBatch, len(b.toLoad))]
		if err := b.loadHours(ctx, batch); err != nil {
			return err
		}
		b.toLoad = b.toLoad[len(batch):]
	}
	b.loaded = true
	return nil
}

func (b *Book) loadHours(ctx context.Context, hours []int64) error {
	client, err := b.store.current()
	if err != nil {
		return err
	}
	keys := make([]string, len(hours))
	for i, hour := range hours {
		keys[i] = storePrefix + hourKey(hour)
	}
	values, found, err := client.KVMGet(ctx, keys...)
	if err != nil {
		values, found = make([][]byte, len(keys)), make([]bool, len(keys))
		var failed error
		answered := false
		lost := 0
		for i, key := range keys {
			value, ok, errGet := client.KVGet(ctx, key)
			if errGet != nil {
				failed = errGet
				lost++
				continue
			}
			answered = true
			values[i], found[i] = value, ok
		}
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
		if !answered {
			return failed
		}
		b.lost += lost
	}
	for i, hour := range hours {
		if !found[i] {
			continue
		}
		var lines []storedLine
		if err = decodeValue(values[i], &lines); err != nil {
			b.lost++
			log.Warnf("key budgets: the use of one stored hour can't be read: %v", err)
			continue
		}
		b.addStored(hour, lines)
	}
	return nil
}

func (b *Book) addStored(hour int64, lines []storedLine) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, stored := range lines {
		b.add(EntryKey{
			Hour: hour, Key: stored.Key, Provider: stored.Provider, Login: stored.Login,
			Model: stored.Model, Band: stored.Band, Tier: stored.Tier,
		}, Tokens{
			Calls: stored.Calls, Failed: stored.Failed, Uncached: stored.Uncached, CacheRead: stored.CacheRead,
			CacheWrite5m: stored.CacheWrite5m, CacheWrite1h: stored.CacheWrite1h, Output: stored.Output,
			Unclassified: stored.Unclassified, WebSearches: stored.WebSearches,
		}, false)
	}
}

func (b *Book) Flush(ctx context.Context) error {
	return b.flush(ctx, time.Now())
}

func (b *Book) flush(ctx context.Context, now time.Time) error {
	b.flushing.Lock()
	defer b.flushing.Unlock()
	if err := b.load(ctx, now); err != nil {
		return err
	}
	b.forget(hourOf(now) - keepHours*hourSeconds)
	client, err := b.store.current()
	if err != nil {
		return err
	}
	if b.writtenTo != nil && b.writtenTo != client {
		b.markAllDirty()
	}
	b.writtenTo = client
	var failed error
	for _, hour := range b.dirtyHours() {
		lines := b.takeHour(hour)
		encoded, errEncode := encodeValue(lines)
		if errEncode == nil {
			errEncode = setValue(ctx, client, hourKey(hour), encoded, keepFor)
		}
		if errEncode != nil {
			b.markDirty(hour)
			failed = errors.Join(failed, errEncode)
		}
	}
	return failed
}

func (b *Book) dirtyHours() []int64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var dirty []int64
	for at, hour := range b.hours {
		if hour.dirty {
			dirty = append(dirty, at)
		}
	}
	return dirty
}

func (b *Book) takeHour(at int64) []storedLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	hour := b.hours[at]
	hour.dirty = false
	lines := make([]storedLine, 0, len(hour.lines))
	for entry, tokens := range hour.lines {
		lines = append(lines, storedLine{
			Key: entry.key, Provider: entry.provider, Login: entry.login, Model: entry.model,
			Band: entry.band, Tier: entry.tier,
			Calls: tokens.Calls, Failed: tokens.Failed, Uncached: tokens.Uncached, CacheRead: tokens.CacheRead,
			CacheWrite5m: tokens.CacheWrite5m, CacheWrite1h: tokens.CacheWrite1h, Output: tokens.Output,
			Unclassified: tokens.Unclassified, WebSearches: tokens.WebSearches,
		})
	}
	return lines
}

func (b *Book) markDirty(at int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if hour := b.hours[at]; hour != nil {
		hour.dirty = true
	}
}

func (b *Book) markAllDirty() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, hour := range b.hours {
		hour.dirty = true
	}
}

func (b *Book) forget(oldest int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if oldest <= b.oldest {
		return
	}
	b.oldest = oldest
	for at := range b.hours {
		if at < oldest {
			delete(b.hours, at)
		}
	}
	for used, at := range b.models {
		if at < oldest {
			delete(b.models, used)
		}
	}
}
