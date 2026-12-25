package keybudget

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

type gateway struct {
	t            *testing.T
	now          time.Time
	store        kvstore.KVClient
	storeOff     bool
	ledgerIsSlow bool
	block        *config.KeyBudgetsConfig
	enabled      bool
	budgets      *Budgets
	learning     *Learning
	feed         *EventFeed
	used         float64
}

func newGateway(t *testing.T) *gateway {
	g := &gateway{t: t, now: testNow, store: openStore(t), block: testBlock(filepath.Join(t.TempDir(), "names.json")), enabled: true}
	usdPerMillion := 1.0
	g.block.Prices = map[string]config.ModelPrice{"claude-opus-5-5": {Input: &usdPerMillion}}
	writeNames(t, g.block.NamesFile, map[string]string{"k1": "product"})
	g.start()
	t.Cleanup(g.stop)
	return g
}

func (g *gateway) start() {
	kv := NewKV(func() (kvstore.KVClient, bool, error) { return g.store, !g.storeOff, nil })
	g.budgets = newBudgets(Deps{Enabled: func(string) bool { return g.enabled }}, kv, func() time.Time { return g.now })
	g.budgets.state.Store(&state{block: g.block, zone: time.UTC, keys: map[string]config.KeyBudgetKey{"manager": {Mode: config.KeyBudgetModeControl}}})
	prices, err := NewPrices(g.block.Prices, g.block.CacheReadWeight)
	if err != nil {
		g.t.Fatal(err)
	}
	g.budgets.ledger.SetPrices(prices)
	if !g.ledgerIsSlow {
		g.budgets.flush(context.Background())
	}
	g.feed = NewEventFeed(kv, func() time.Time { return g.now })
	g.budgets.Join(Neighbours{Feed: g.feed})
	g.learning = StartLearning(g.budgets)
}

func (g *gateway) stop() {
	if err := g.learning.Finish(context.Background()); err != nil {
		g.t.Error(err)
	}
	g.budgets.flush(context.Background())
}

func (g *gateway) spend(usd float64) {
	g.budgets.ledger.Add(EntryKey{Hour: hourOf(g.now), Key: "product", Provider: "claude", Login: "a", Model: "claude-opus-5-5"},
		Tokens{Calls: 1, Uncached: int64(usd * 1e6)})
}

func (g *gateway) poll() {
	g.now = g.now.Add(poll)
	levels := []LoginLevels{{
		AuthID: "a", Index: "a", Provider: "claude", Masked: "a…@example.com", ReadAt: g.now,
		Levels: []Level{{Window: Window7d, Used: g.used}},
	}}
	g.budgets.SetLevels(levels)
	g.learning.Learn(levels)
	if err := g.learning.Finish(context.Background()); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gateway) points(count int, usdPerPoint float64) {
	for range count {
		g.spend(usdPerPoint)
		g.used++
		g.poll()
	}
}

func (g *gateway) blocks() int { return g.budgets.Neighbours().Rates.Check("claude").Blocks }

func (g *gateway) rate() float64 {
	usd, _ := g.budgets.Neighbours().Rates.PerPercent("a", Window7d)
	return usd
}

func TestLearnedRatesAreShownAndSurviveARestart(t *testing.T) {
	g := newGateway(t)
	g.poll()
	g.points(15, 30)
	want := 30.0
	if !near(g.rate(), want, 0.01) || g.blocks() != 1 {
		t.Fatalf("rate %v, blocks %d", g.rate(), g.blocks())
	}
	g.stop()
	g.start()
	if !near(g.rate(), want, 0.01) || g.blocks() != 1 {
		t.Fatalf("after a restart: rate %v, blocks %d", g.rate(), g.blocks())
	}
	g.points(5, 30)
	if g.blocks() != 2 {
		t.Fatalf("the restart cost a block: %d", g.blocks())
	}
	claude := statusOf(t, g.budgets, "manager").Get("providers.0")
	login := claude.Get("logins.0")
	if claude.Get("error_check.blocks").Int() != 2 || claude.Get("error_check.outside_use").Raw != "0" ||
		login.Get("usd_per_percent").Float() != g.rate() || login.Get("outside_use").Raw != "0" || login.Get("free_resets").Raw != "null" {
		t.Errorf("status: %s", claude.Raw)
	}
}

func TestAJumpIsInTheStatusAndTheFeed(t *testing.T) {
	g := newGateway(t)
	g.poll()
	g.points(70, 30)
	g.used = 0
	g.poll()
	g.points(30, 30)
	check := func() ojson.Result { return statusOf(t, g.budgets, "manager").Get("providers.0.error_check") }
	if check().Get("blocks").Int() != 10 || check().Get("rate_jump").Raw != "null" {
		t.Fatalf("before: %s", check().Raw)
	}
	g.points(20, 15)
	jump := check().Get("rate_jump")
	if !near(jump.Get("from_usd").Float(), 29, 1) || !near(jump.Get("to_usd").Float(), 15, 0.01) || jump.Get("since").String() != g.now.Format(time.RFC3339) {
		t.Fatalf("after: %s", check().Raw)
	}
	if err := g.feed.Flush(context.Background(), g.now); err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]int{RoleManager: 1, RoleReader: 0} {
		page, err := g.feed.Page("", 10, SeenBy(Caller{Key: "app", Role: role}), g.now)
		if err != nil || len(page.Events) != want {
			t.Fatalf("a %s sees %+v %v", role, page, err)
		}
		for _, event := range page.Events {
			if event.Kind != "rate_jump" || event.Provider != "claude" || event.Detail["to_usd"] != jump.Get("to_usd").Float() || event.Detail["since"] != jump.Get("since").String() {
				t.Fatalf("event %+v, status %s", event, jump.Raw)
			}
		}
	}
}

func TestNothingIsLearnedBeforeTheLedgerIsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		slow, off bool
		rate      float64
	}{
		"the ledger is still being read": {slow: true, rate: 28},
		"the store is off":               {off: true, rate: 0},
	} {
		g := newGateway(t)
		g.poll()
		g.points(5, 28)
		g.stop()
		g.ledgerIsSlow, g.storeOff = tc.slow, tc.off
		g.start()
		g.points(3, 28)
		if g.rate() != tc.rate || g.blocks() != 0 {
			t.Errorf("%s: rate %v, blocks %d", name, g.rate(), g.blocks())
		}
		g.storeOff = false
		g.budgets.flush(context.Background())
		g.points(2, 28)
		if check := g.budgets.Neighbours().Rates.Check("claude"); check.Blocks != 1 || check.Good != 1 || g.rate() != 28 {
			t.Errorf("%s, then read: rate %v, check %+v", name, g.rate(), check)
		}
	}
}

func TestWhileNothingIsCountedNothingIsLearned(t *testing.T) {
	for name, off := range map[string]func(g *gateway){
		"for a whole block": func(g *gateway) { g.points(12, 0) },
		"between two polls": func(g *gateway) {
			g.learning.CountingSwitched()
			g.used += 2
			g.learning.CountingSwitched()
		},
	} {
		g := newGateway(t)
		g.poll()
		g.points(8, 30)
		inForce := g.budgets.state.Swap(nil)
		off(g)
		g.budgets.state.Store(inForce)
		g.poll()
		g.points(9, 30)
		if g.blocks() != 0 || g.rate() != 28 {
			t.Errorf("%s: blocks %d, rate %v", name, g.blocks(), g.rate())
		}
		g.points(1, 30)
		if g.blocks() != 1 {
			t.Errorf("%s: the next block isn't counted: %d", name, g.blocks())
		}
	}
}

func TestOtherPricesCutTheOpenBlock(t *testing.T) {
	g := newGateway(t)
	price, weight := 50.0, 0.5
	for name, change := range map[string]func(block *config.KeyBudgetsConfig){
		"an own price": func(block *config.KeyBudgetsConfig) {
			block.Prices = map[string]config.ModelPrice{"m": {Input: &price}}
		},
		"the cache read weight": func(block *config.KeyBudgetsConfig) { block.CacheReadWeight = weight },
	} {
		before := g.budgets.pricedBy()
		block := *g.block
		change(&block)
		g.budgets.state.Store(&state{block: &block, zone: time.UTC})
		if g.budgets.pricedBy() == before {
			t.Errorf("%s isn't seen", name)
		}
		same := block
		g.budgets.state.Store(&state{block: &same, zone: time.UTC})
		if g.budgets.pricedBy() != g.budgets.pricedBy() {
			t.Errorf("%s: it changes on its own", name)
		}
		g.budgets.state.Store(&state{block: g.block, zone: time.UTC})
	}
}

type stuckStore struct {
	fakeStore
	entered, leave chan struct{}
}

func (s *stuckStore) Save(string, any, time.Duration) {
	s.entered <- struct{}{}
	<-s.leave
	panic("boom")
}

func TestAPollNeverWaitsForTheRatesOrFallsWithThem(t *testing.T) {
	g := newGateway(t)
	store := &stuckStore{entered: make(chan struct{}), leave: make(chan struct{})}
	g.learning.rates.store = store
	at := func(used float64) []LoginLevels {
		return []LoginLevels{{AuthID: "a", Index: "a", Provider: "claude", ReadAt: g.now.Add(time.Duration(used) * time.Second), Levels: []Level{{Window: Window7d, Used: used}}}}
	}
	g.now = g.now.Add(time.Minute)
	g.learning.Learn(at(1))
	<-store.entered
	g.learning.Learn(at(2))
	g.learning.Learn(at(3))
	timedOut, cancel := context.WithCancel(context.Background())
	cancel()
	if g.learning.Finish(timedOut) == nil {
		t.Error("finished while the rates are stuck")
	}
	store.leave <- struct{}{}
	<-store.entered
	store.leave <- struct{}{}
	if err := g.learning.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if open := g.learning.rates.providers["claude"].Windows["a"][Window7d].Open; open.Used != 3 {
		t.Errorf("open block = %+v, want the first, whose panic ended nothing, then only the newest", open)
	}
	if codes := problemCodes(g.budgets); codes != ProblemInternal {
		t.Errorf("problems = %q", codes)
	}
	g.learning.rates.store = &fakeStore{values: map[string]string{}}
	g.learning.Learn(nil)
}

func TestNoBudgetsLearnNothing(t *testing.T) {
	learning := StartLearning(nil)
	learning.Learn([]LoginLevels{{}})
	learning.LoginSwitched("a", false)
	learning.CountingSwitched()
	if err := learning.Finish(context.Background()); err != nil || learning != nil {
		t.Fatal(learning, err)
	}
}
