package keybudget

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
)

type Learning struct {
	budgets *Budgets
	rates   *RateBook

	mu       sync.Mutex
	next     []LoginLevels
	teaching chan struct{}
}

func StartLearning(b *Budgets) *Learning {
	if b == nil {
		return nil
	}
	rates := NewRateBook(b.deps, b.Neighbours(), RateSettings{Margin: b.holdMargin, Prices: b.pricedBy, Since: b.ratesSince, Now: b.now})
	b.Join(Neighbours{Rates: rates})
	return &Learning{budgets: b, rates: rates}
}

func (l *Learning) Learn(levels []LoginLevels) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next = levels
	if l.next != nil && l.teaching == nil {
		l.teaching = make(chan struct{})
		go l.teach(l.teaching)
	}
}

func (l *Learning) teach(ended chan struct{}) {
	defer close(ended)
	for {
		l.mu.Lock()
		levels := l.next
		l.next = nil
		if levels == nil {
			l.teaching = nil
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		l.observe(levels)
	}
}

func (l *Learning) observe(levels []LoginLevels) {
	defer l.budgets.recovered("the rates learned nothing from a poll")
	if !l.budgets.Counting() {
		l.rates.Interrupt(l.budgets.now())
		return
	}
	if loaded, _ := l.budgets.ledger.Loaded(); loaded {
		l.rates.Observe(levels, l.budgets.ledger, l.budgets.now())
	}
}

func (l *Learning) Finish(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	teaching := l.teaching
	l.mu.Unlock()
	if teaching == nil {
		return nil
	}
	select {
	case <-teaching:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Learning) LoginSwitched(index string, on bool) {
	if l == nil {
		return
	}
	defer l.budgets.recovered("a login switched on or off didn't end its block")
	l.rates.Switched(index, on, l.budgets.now())
}

func (l *Learning) CountingSwitched() {
	if l == nil {
		return
	}
	defer l.budgets.recovered("budgets switched on or off didn't end the blocks")
	l.rates.Interrupt(l.budgets.now())
}

func (b *Budgets) Counting() bool { return b != nil && b.state.Load() != nil }

func (b *Budgets) holdMargin() float64 {
	if current := b.state.Load(); current != nil {
		return current.block.HoldMargin
	}
	return defaultMargin
}

func (b *Budgets) ratesSince(provider string) time.Time {
	if current := b.state.Load(); current != nil {
		return current.block.RatesCountFrom(provider)
	}
	return time.Time{}
}

func (b *Budgets) pricedBy() string {
	current := b.state.Load()
	if current == nil {
		return ""
	}
	own := fnv.New64a()
	for _, model := range slices.Sorted(maps.Keys(current.block.Prices)) {
		price, err := json.Marshal(current.block.Prices[model])
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(own, "%s=%s\n", model, price)
	}
	return fmt.Sprintf("%s reads*%g own:%x", b.ledger.PricesAt().UTC().Format(time.RFC3339), current.block.CacheReadWeight, own.Sum64())
}
