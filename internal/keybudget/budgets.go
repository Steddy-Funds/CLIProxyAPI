package keybudget

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const (
	flushEvery       = 10 * time.Second
	levelsStaleAfter = time.Hour

	everyCacheReadCounts = 1
)

const (
	ProblemBadBlock        = "bad_block"
	ProblemNamesMissing    = "names_file_missing"
	ProblemNamesUnreadable = "names_file_unreadable"
	ProblemLedgerNotLoaded = "ledger_not_loaded"
	ProblemLedgerDamaged   = "ledger_damaged"
	ProblemLedgerNotSaved  = "ledger_not_saved"
	ProblemPrices          = "prices_missing"
	ProblemInternal        = "internal_error"

	ProblemChildKeysNotLoaded = "child_keys_not_loaded"
	ProblemChildKeysNotSaved  = "child_keys_not_saved"

	childKeysNotLoaded = "the child keys can't be read yet, so their calls are answered with 503"
	childKeysNotSaved  = "the latest use of child keys isn't written, and a restart would lose it"
)

type Budgets struct {
	deps   Deps
	now    func() time.Time
	ledger *Book
	store  *KV

	children   *ChildKeys
	clientKeys atomic.Pointer[[]string]
	dayIsWhole atomic.Bool

	state    atomic.Pointer[state]
	names    atomic.Pointer[keyNames]
	levels   atomic.Pointer[[]LoginLevels]
	others   atomic.Pointer[Neighbours]
	problems problems

	describers []Describer

	mu   sync.Mutex
	stop context.CancelFunc
	done chan struct{}
}

type state struct {
	block *config.KeyBudgetsConfig
	keys  map[string]config.KeyBudgetKey
	zone  *time.Location
}

func (s *state) mode(key string) string {
	if listed, ok := s.keys[key]; ok {
		return listed.Mode
	}
	return config.KeyBudgetModeFree
}

func (s *state) midnight(now time.Time) time.Time {
	local := now.In(s.zone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.zone)
}

func New(deps Deps) *Budgets { return newBudgets(deps, NewKV(nil), time.Now) }

func newBudgets(deps Deps, store *KV, now func() time.Time) *Budgets {
	prices, err := NewPrices(nil, everyCacheReadCounts)
	budgets := &Budgets{deps: deps, now: now, store: store, ledger: NewBook(store, prices), children: newStoredChildKeys(store)}
	budgets.others.Store(&Neighbours{Ledger: budgets.ledger, Store: store, Children: budgets.children})
	budgets.reportPrices(err)
	return budgets
}

func (b *Budgets) Neighbours() Neighbours {
	if b == nil {
		return Neighbours{}.OrNone()
	}
	parts := *b.others.Load()
	if parts.Controls == nil {
		if current := b.state.Load(); current != nil {
			parts.Controls = NoControls{Keys: current.block.Keys}
		}
	}
	return parts.OrNone()
}

func (b *Budgets) Join(n Neighbours) {
	b.mu.Lock()
	defer b.mu.Unlock()
	parts := *b.others.Load()
	if n.Rates != nil {
		parts.Rates = n.Rates
	}
	if n.Pots != nil {
		parts.Pots = n.Pots
	}
	if n.Controls != nil {
		parts.Controls = n.Controls
	}
	if n.Feed != nil {
		parts.Feed = n.Feed
	}
	b.others.Store(&parts)
}

type Describer interface {
	Describe(status *Status, now time.Time)
}

func (b *Budgets) DescribeWith(part Describer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.describers = append(slices.Clip(b.describers), part)
}

func (b *Budgets) describe(status *Status, now time.Time) {
	b.mu.Lock()
	parts := b.describers
	b.mu.Unlock()
	for _, part := range parts {
		func() {
			defer b.recovered("part of the status is missing")
			part.Describe(status, now)
		}()
	}
}

func (b *Budgets) Block() *config.KeyBudgetsConfig {
	if b == nil {
		return nil
	}
	if current := b.state.Load(); current != nil {
		return current.block
	}
	return nil
}

func (b *Budgets) SetLevels(levels []LoginLevels) {
	if b != nil {
		b.levels.Store(&levels)
	}
}

func (b *Budgets) Apply(block *config.KeyBudgetsConfig) {
	if b == nil {
		return
	}
	defer b.recovered("the block wasn't applied")
	b.mu.Lock()
	defer b.mu.Unlock()
	if block == nil {
		b.children.SetParents(nil)
		b.state.Store(nil)
		b.problems.clear(ProblemBadBlock)
		return
	}
	if err := block.Validate(); err != nil {
		if b.problems.set(ProblemBadBlock, err.Error(), b.now()) {
			log.Warnf("key budgets: the block is not used, the last good one stays: %v", err)
		}
		return
	}
	b.problems.clear(ProblemBadBlock)
	current := b.state.Load()
	if current != nil && current.block.SameSettings(block) {
		return
	}
	zone, err := time.LoadLocation(block.Timezone)
	if err != nil {
		zone = time.UTC
	}
	next := &state{block: block, zone: zone, keys: make(map[string]config.KeyBudgetKey, len(block.Keys))}
	var parents []string
	for _, key := range block.Keys {
		next.keys[key.Name] = key
		if key.MayHaveChildren {
			parents = append(parents, key.Name)
		}
	}
	b.children.SetParents(parents)
	b.loadChildKeys(context.Background())
	prices, errPrices := NewPrices(block.Prices, block.CacheReadWeight)
	b.reportPrices(errPrices)
	b.ledger.SetPrices(prices)
	b.readNames(block.NamesFile, current == nil || current.block.NamesFile != block.NamesFile)
	b.state.Store(next)
	b.startLocked()
}

func (b *Budgets) reportPrices(err error) {
	if err == nil {
		b.problems.clear(ProblemPrices)
		return
	}
	if b.problems.set(ProblemPrices, "the shipped prices can't be read, so dollars are missing", b.now()) {
		log.Errorf("key budgets: %v", err)
	}
}

func (b *Budgets) readNames(path string, fresh bool) {
	if !fresh && b.names.Load().current(path) {
		return
	}
	names, problem := readNames(path)
	if problem != nil {
		if fresh {
			b.names.Store(nil)
		}
		if b.problems.set(problem.Code, problem.Message, b.now()) {
			log.Warnf("key budgets: %s", problem.Message)
		}
		other := ProblemNamesMissing
		if problem.Code == other {
			other = ProblemNamesUnreadable
		}
		b.problems.clear(other)
		return
	}
	b.names.Store(names)
	b.problems.clear(ProblemNamesMissing)
	b.problems.clear(ProblemNamesUnreadable)
}

type Settled struct {
	Key     string
	Control bool
}

func (b *Budgets) Settle(principal string, header http.Header, frame []byte) (settled Settled) {
	if b == nil {
		return Settled{}
	}
	current := b.state.Load()
	if current == nil {
		return Settled{}
	}
	defer func() {
		if cause := recover(); cause != nil {
			b.panicked("a call has no key name", cause)
			settled = Settled{}
		}
	}()
	names := b.names.Load()
	if names == nil {
		return Settled{}
	}
	name := names.Of(principal)
	key, listed := current.keys[name]
	if !listed {
		return Settled{Key: name}
	}
	if key.Mode == config.KeyBudgetModeControl {
		return Settled{Key: name, Control: true}
	}
	if key.SubagentsAs != "" && isSubagent(header, frame) {
		return Settled{Key: key.SubagentsAs}
	}
	return Settled{Key: name}
}

func (b *Budgets) startLocked() {
	if b.stop != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.stop, b.done = cancel, make(chan struct{})
	go b.run(ctx, b.done)
}

func (b *Budgets) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(flushEvery)
	defer ticker.Stop()
	for {
		b.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (b *Budgets) tick(ctx context.Context) {
	defer b.recovered("the ledger wasn't written")
	if current := b.state.Load(); current != nil {
		b.readNames(current.block.NamesFile, false)
	}
	b.flush(ctx)
}

func (b *Budgets) flush(ctx context.Context) {
	now := b.now()
	errLoad := b.ledger.Load(ctx, now)
	if ctx.Err() != nil {
		return
	}
	b.report(ProblemLedgerNotLoaded, "earlier use isn't read yet, so what is shown began with this start", errLoad, now)
	if _, lost := b.ledger.Loaded(); lost > 0 {
		b.problems.set(ProblemLedgerDamaged, "some hours of earlier use can't be read and are missing", now)
	}
	b.flushChildKeys(ctx, now)
	errFlush := b.store.Flush(ctx)
	if errLoad == nil {
		errFlush = errors.Join(b.ledger.flush(ctx, now), errFlush)
	}
	b.report(ProblemLedgerNotSaved, "the latest use isn't written, and a restart would lose it", errFlush, now)
}

func (b *Budgets) report(code, message string, err error, now time.Time) {
	if err == nil {
		b.problems.clear(code)
		return
	}
	if b.problems.set(code, message, now) {
		log.Warnf("key budgets: %s: %v", message, err)
	}
}

func (b *Budgets) Shutdown(ctx context.Context) {
	if b == nil {
		return
	}
	defer b.recovered("the ledger wasn't written")
	b.mu.Lock()
	stop, done := b.stop, b.done
	b.stop, b.done = nil, nil
	b.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	select {
	case <-done:
	case <-ctx.Done():
	}
	b.flush(ctx)
	b.state.Store(nil)
}

func (b *Budgets) recovered(lost string) {
	if cause := recover(); cause != nil {
		b.panicked(lost, cause)
	}
}

func (b *Budgets) panicked(lost string, cause any) {
	if b.problems.set(ProblemInternal, "an internal error: "+lost, b.now()) {
		log.Errorf("key budgets: internal error, %s: %s", lost, panicWithoutItsValue(cause))
	}
}

func panicWithoutItsValue(cause any) string {
	if err, ok := cause.(runtime.Error); ok {
		return err.Error()
	}
	return fmt.Sprintf("a panic with a %T", cause)
}

type problems struct {
	mu   sync.Mutex
	open map[string]Problem
}

func (p *problems) set(code, message string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	known, ok := p.open[code]
	if ok && known.Message == message {
		return false
	}
	if !ok {
		known.Since = now.UTC().Truncate(time.Second)
	}
	if p.open == nil {
		p.open = map[string]Problem{}
	}
	p.open[code] = Problem{Code: code, Message: message, Since: known.Since}
	return true
}

func (p *problems) clear(code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.open, code)
}

func (p *problems) list() []Problem {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := make([]Problem, 0, len(p.open))
	for _, problem := range p.open {
		list = append(list, problem)
	}
	slices.SortFunc(list, func(a, b Problem) int { return strings.Compare(a.Code, b.Code) })
	return list
}
