package keybudget

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

var testNow = time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)

type flakyClient struct {
	kvstore.KVClient
	mu      sync.Mutex
	getErr  func(key string) error
	setErr  error
	sets    []string
	synced  int
	syncErr error
	bounded bool
	onWrite func()
}

func (c *flakyClient) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if c.getErr != nil {
		if err := c.getErr(key); err != nil {
			return nil, false, err
		}
	}
	return c.KVClient.KVGet(ctx, key)
}

func (c *flakyClient) KVMGet(ctx context.Context, keys ...string) ([][]byte, []bool, error) {
	if c.getErr != nil {
		for _, key := range keys {
			if err := c.getErr(key); err != nil {
				return nil, nil, err
			}
		}
	}
	return c.KVClient.KVMGet(ctx, keys...)
}

func (c *flakyClient) KVSet(ctx context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	if c.onWrite != nil {
		c.onWrite()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.setErr != nil {
		return false, c.setErr
	}
	_, c.bounded = ctx.Deadline()
	c.sets = append(c.sets, key)
	return c.KVClient.KVSet(ctx, key, value, opts)
}

func (c *flakyClient) KVSync(context.Context) error {
	c.synced++
	return c.syncErr
}

func openStore(t testing.TB) *flakyClient {
	t.Helper()
	store, err := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "kv.db"), kvstore.WithSyncMode("never"), kvstore.WithNowFunc(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &flakyClient{KVClient: store}
}

func storeOn(client kvstore.KVClient) *KV {
	return NewKV(func() (kvstore.KVClient, bool, error) { return client, client != nil, nil })
}

func use(key, provider, login string, at time.Time) EntryKey {
	return EntryKey{Hour: hourOf(at), Key: key, Provider: provider, Login: login, Model: "claude-opus-5-5"}
}

func million(calls int64) Tokens { return Tokens{Calls: calls, Uncached: 1_000_000} }

func TestLedgerSumsWhatTheFilterPicks(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	hour := testNow.Truncate(time.Hour)
	ledger.Add(use("a", "claude", "1", hour), million(1))
	ledger.Add(use("a", "claude", "1", hour), million(1))
	ledger.Add(use("a", "claude", "2", hour.Add(-time.Hour)), million(1))
	ledger.Add(use("a", "codex", "3", hour.Add(-48*time.Hour)), million(1))
	ledger.Add(use("b", "claude", "1", hour), million(1))
	for name, test := range map[string]struct {
		filter Filter
		calls  int64
	}{
		"everything":               {Filter{}, 5},
		"key":                      {Filter{Key: "a"}, 4},
		"key and provider":         {Filter{Key: "a", Provider: "claude"}, 3},
		"login":                    {Filter{Login: "1"}, 3},
		"since is included":        {Filter{Since: hour}, 3},
		"since's hour counts full": {Filter{Since: hour.Add(-time.Minute)}, 4},
		"until is not":             {Filter{Since: hour.Add(-49 * time.Hour), Until: hour}, 2},
		"nothing":                  {Filter{Key: "c"}, 0},
	} {
		sum := ledger.Sum(test.filter, testNow)
		if sum.Calls != test.calls || sum.Tokens.Uncached != test.calls*1_000_000 || !closeTo(sum.USD, 4*float64(test.calls)) {
			t.Errorf("%s: %+v, want %d calls", name, sum, test.calls)
		}
	}
	if sums := ledger.ByKey(hour.Add(-time.Hour), testNow); sums["a"]["claude"].Calls != 3 || sums["b"]["claude"].Calls != 1 || len(sums["a"]) != 1 {
		t.Errorf("by key: %+v", sums)
	}
}

func TestNewPricesApplyToPastUse(t *testing.T) {
	ledger := NewBook(storeOn(nil), &Prices{})
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	if usd := ledger.Sum(Filter{}, testNow).USD; usd != 0 {
		t.Fatalf("no price, but %v dollars", usd)
	}
	ledger.SetPrices(testPrices(t, nil))
	if sum := ledger.Sum(Filter{}, testNow); !closeTo(sum.USD, 4) || sum.Calls != 1 {
		t.Errorf("after new prices: %+v", sum)
	}
}

func TestLedgerSurvivesARestart(t *testing.T) {
	store, ctx := storeOn(openStore(t)), context.Background()
	ledger := NewBook(store, testPrices(t, nil))
	every := Tokens{Calls: 9, Failed: 1, Uncached: 2, CacheRead: 3, CacheWrite5m: 4, CacheWrite1h: 5, Output: 6, Unclassified: 7, WebSearches: 8}
	entry := use("a", "claude", "1", testNow)
	entry.Band, entry.Tier = 2, TierFast
	ledger.Add(entry, every)
	ledger.Add(use("b", "codex", "2", testNow.Add(-6*24*time.Hour)), million(1))
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}

	next := NewBook(store, testPrices(t, nil))
	next.Add(use("a", "claude", "1", testNow), million(1))
	if err := next.Load(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	at := line{key: next.id("a"), provider: next.id("claude"), login: next.id("1"), model: next.id("claude-opus-5-5"), band: 2, tier: next.id(TierFast)}
	if stored := *next.hours[hourOf(testNow)].lines.sumOf(at); stored != every {
		t.Errorf("stored %+v, want %+v", stored, every)
	}
	want := ledger.Sum(Filter{}, testNow)
	want.add(million(1), Cost{USD: 4, MeterUSD: 4})
	if got := next.Sum(Filter{}, testNow); got.Calls != want.Calls || got.Tokens != want.Tokens || !closeTo(got.USD, want.USD) {
		t.Errorf("after a restart %+v, want %+v", got, want)
	}
	if err := next.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	third := NewBook(store, testPrices(t, nil))
	if err := third.Load(ctx, testNow); err != nil || third.Sum(Filter{}, testNow).Calls != want.Calls {
		t.Errorf("what came in before the load is lost: %+v %v", third.Sum(Filter{}, testNow), err)
	}
}

func TestAnHourThatIsOverStillTakesALateCall(t *testing.T) {
	ledger, ctx := NewBook(storeOn(openStore(t)), testPrices(t, nil)), context.Background()
	hourAgo := testNow.Add(-time.Hour)
	ledger.Add(use("a", "claude", "1", hourAgo), million(1))
	ledger.Add(use("b", "claude", "1", hourAgo), million(1))
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if hour := ledger.hours[hourOf(hourAgo)]; hour.lines.index != nil || hour.spends.index != nil {
		t.Error("an hour that is over keeps its index in memory")
	}
	ledger.Add(use("b", "claude", "1", hourAgo), million(1))
	ledger.Add(use("c", "claude", "1", hourAgo), million(1))
	for key, calls := range map[string]int64{"a": 1, "b": 2, "c": 1} {
		if sum := ledger.Sum(Filter{Key: key}, testNow); sum.Calls != calls || !closeTo(sum.USD, 4*float64(calls)) {
			t.Errorf("%s: %+v", key, sum)
		}
	}
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	next := NewBook(ledger.store, testPrices(t, nil))
	if err := next.Load(ctx, testNow); err != nil || next.Sum(Filter{}, testNow).Calls != 4 {
		t.Errorf("after a restart %+v %v", next.Sum(Filter{}, testNow), err)
	}
}

func TestAFilterNamingSomethingNeverSeenMatchesNothing(t *testing.T) {
	ledger := NewBook(storeOn(openStore(t)), testPrices(t, nil))
	ledger.Add(use("claude", "claude", "1", testNow), million(1))
	for _, filter := range []Filter{{Key: "nobody"}, {Provider: "nobody"}, {Login: "nobody"}, {Key: "claude", Login: "nobody"}} {
		if sum := ledger.Sum(filter, testNow); sum.Calls != 0 {
			t.Errorf("%+v finds %d calls", filter, sum.Calls)
		}
	}
	if sum := ledger.Sum(Filter{Key: "claude", Provider: "claude", Login: "1"}, testNow); sum.Calls != 1 {
		t.Errorf("its own filter finds %d calls", sum.Calls)
	}
}

func TestNothingIsWrittenBeforeEverythingStoredIsRead(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	before := NewBook(storeOn(client), testPrices(t, nil))
	before.Add(use("a", "claude", "1", testNow), million(5))
	if err := before.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	client.sets = nil
	client.getErr = func(string) error { return errors.New("disk trouble") }
	ledger := NewBook(storeOn(client), testPrices(t, nil))
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	if err := ledger.flush(ctx, testNow); err == nil || len(client.sets) != 0 {
		t.Fatalf("wrote %v over what couldn't be read, error %v", client.sets, err)
	}
	if merges := ledger.MergesOfEarlierUse(); merges != 0 {
		t.Errorf("%d merges with nothing read", merges)
	}
	client.getErr = nil
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if merges := ledger.MergesOfEarlierUse(); merges != 1 {
		t.Errorf("%d merges for one stored hour", merges)
	}
	if loaded, lost := ledger.Loaded(); !loaded || lost != 0 || ledger.Sum(Filter{}, testNow).Calls != 6 {
		t.Errorf("loaded %v, lost %d, %+v", loaded, lost, ledger.Sum(Filter{}, testNow))
	}
}

func TestDamagedHoursCostOnlyThemselves(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	before := NewBook(storeOn(client), testPrices(t, nil))
	for i := range 4 {
		before.Add(use("a", "claude", "1", testNow.Add(-time.Duration(i)*time.Hour)), million(1))
	}
	if err := before.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	damaged := storePrefix + hourKey(hourOf(testNow.Add(-time.Hour)))
	client.getErr = func(key string) error {
		if key == damaged {
			return errors.New("bad envelope")
		}
		return nil
	}
	if _, err := client.KVSet(ctx, storePrefix+hourKey(hourOf(testNow.Add(-2*time.Hour))), []byte(`{"v":1,"d":{`), kvstore.KVSetOptions{}); err != nil {
		t.Fatal(err)
	}
	ledger := NewBook(storeOn(client), testPrices(t, nil))
	if err := ledger.Load(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if loaded, lost := ledger.Loaded(); !loaded || lost != 2 || ledger.Sum(Filter{}, testNow).Calls != 2 {
		t.Errorf("loaded %v, lost %d, %+v", loaded, lost, ledger.Sum(Filter{}, testNow))
	}
}

func TestFailedWriteIsTriedAgain(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	ledger := NewBook(storeOn(client), testPrices(t, nil))
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	client.setErr = errors.New("disk full")
	if ledger.flush(ctx, testNow) == nil {
		t.Fatal("a failed write passed")
	}
	client.setErr = nil
	if err := ledger.flush(ctx, testNow); err != nil || len(client.sets) != 1 {
		t.Fatalf("wrote %v, %v", client.sets, err)
	}
	if err := ledger.flush(ctx, testNow); err != nil || len(client.sets) != 1 {
		t.Errorf("an hour that didn't change was written again: %v, %v", client.sets, err)
	}
}

func TestUseMovesWithTheStore(t *testing.T) {
	first, second, ctx := openStore(t), openStore(t), context.Background()
	current := kvstore.KVClient(first)
	store := NewKV(func() (kvstore.KVClient, bool, error) { return current, true, nil })
	ledger := NewBook(store, testPrices(t, nil))
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	current = second
	if err := ledger.flush(ctx, testNow); err != nil || len(second.sets) != 1 {
		t.Errorf("the new store has %v, %v", second.sets, err)
	}
}

func TestUseIsKept35Days(t *testing.T) {
	ledger, ctx := NewBook(storeOn(openStore(t)), testPrices(t, nil)), context.Background()
	ledger.Add(use("a", "claude", "1", testNow.Add(-34*24*time.Hour)), million(1))
	ledger.Add(use("a", "claude", "1", testNow.Add(-36*24*time.Hour)), million(1))
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if calls := ledger.Sum(Filter{}, testNow).Calls; calls != 1 || len(ledger.hours) != 1 {
		t.Errorf("%d calls, %d hours", calls, len(ledger.hours))
	}
}

func TestOldUseIsDroppedWithoutAStoreToo(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	later := testNow.Add(36 * 24 * time.Hour)
	ledger.Add(use("a", "claude", "1", later), million(1))
	if err := ledger.Load(context.Background(), later); err == nil {
		t.Fatal("there is a store")
	}
	if len(ledger.hours) != 1 {
		t.Errorf("%d hours are kept", len(ledger.hours))
	}
}

func TestAPanicInRepricingLeavesTheLedgerUsable(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	ledger.Add(use("a", "claude", "1", testNow), million(1))
	for of := range ledger.recent {
		ledger.recent[of] = nil
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("nothing panicked")
			}
		}()
		ledger.SetPrices(testPrices(t, nil))
	}()
	if !ledger.mu.TryLock() {
		t.Fatal("the ledger stays locked")
	}
	ledger.mu.Unlock()
}

func TestRecentIsThe90thPercentileOfTheLastCalls(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	if got := ledger.Recent("a", "claude", testNow); got != 0 {
		t.Errorf("a key that never called: %v", got)
	}
	ledger.addStored(hourOf(testNow), []storedLine{{Key: "a", Provider: "claude", Model: "claude-opus-5-5", Calls: 4, Failed: 2, Uncached: 1_000_000}})
	if got := ledger.Recent("a", "claude", testNow); !closeTo(got, 2) {
		t.Errorf("before the first call since the start: %v, want the week's average", got)
	}
	for range 500 {
		ledger.Add(use("a", "claude", "1", testNow), Tokens{Calls: 1, Uncached: 50_000_000})
	}
	for i := range recentCalls {
		ledger.Add(use("a", "claude", "1", testNow), Tokens{Calls: 1, Uncached: int64(i+1) * 250_000})
	}
	if got := ledger.Recent("a", "claude", testNow); !closeTo(got, 180) {
		t.Errorf("p90 of 1 to 200 dollars: %v", got)
	}
}

func TestRecentLeavesOutRecordsWithoutTokens(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	for range 5 {
		ledger.Add(use("a", "claude", "1", testNow), million(1))
	}
	for range 3 * recentCalls {
		ledger.Add(use("a", "claude", "1", testNow), Tokens{Calls: 1})
		ledger.Add(use("a", "claude", "1", testNow), Tokens{Calls: 1, Failed: 1})
	}
	if got := ledger.Recent("a", "claude", testNow); !closeTo(got, 4) {
		t.Errorf("after many disconnects: %v", got)
	}
	if calls := ledger.Sum(Filter{}, testNow).Calls; calls != 5+6*recentCalls {
		t.Errorf("%d records counted", calls)
	}
}

func TestLedgerUnderConcurrentUse(t *testing.T) {
	ledger, ctx := NewBook(storeOn(openStore(t)), testPrices(t, nil)), context.Background()
	var group sync.WaitGroup
	for worker := range 4 {
		group.Go(func() {
			for i := range 200 {
				ledger.Add(use(fmt.Sprint("key", i%5), "claude", fmt.Sprint(worker), testNow.Add(-time.Duration(i%30)*time.Hour)), million(1))
			}
		})
		group.Go(func() {
			for range 20 {
				ledger.Sum(Filter{Key: "key1"}, testNow)
				ledger.ByKey(testNow.Add(-weekLong), testNow)
				ledger.Recent("key1", "claude", testNow)
				ledger.Unpriced(testNow.Add(-weekLong))
			}
		})
	}
	group.Go(func() {
		for range 5 {
			if err := ledger.flush(ctx, testNow); err != nil {
				t.Error(err)
			}
			ledger.SetPrices(testPrices(t, nil))
		}
	})
	group.Wait()
	if err := ledger.flush(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	next := NewBook(ledger.store, testPrices(t, nil))
	if err := next.Load(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	kept, stored := ledger.Sum(Filter{}, testNow), next.Sum(Filter{}, testNow)
	if kept.Calls != 800 || !closeTo(kept.USD/1000, 3.2) || !reflect.DeepEqual(kept.Tokens, stored.Tokens) {
		t.Errorf("kept %+v, stored %+v", kept, stored)
	}
}

func TestCacheReadWeightChangesOnlyWhatIsWeighedAgainstALogin(t *testing.T) {
	ledger := NewBook(storeOn(nil), testPrices(t, nil))
	tokens := Tokens{Calls: 1, Uncached: 1_000_000, CacheRead: 10_000_000}
	ledger.Add(use("a", "claude", "1", testNow), tokens)
	ledger.addStored(hourOf(testNow), []storedLine{{Key: "stored", Provider: "claude", Model: "claude-opus-5-5", Calls: 1, Uncached: 1_000_000, CacheRead: 10_000_000}})
	for _, test := range []struct{ weight, usd, meterUSD float64 }{{1, 6, 6}, {0.5, 6, 5}, {0, 6, 4}, {1, 6, 6}} {
		prices := testPrices(t, nil)
		prices.cacheReadWeight = test.weight
		ledger.SetPrices(prices)
		for _, key := range []string{"a", "stored"} {
			sum := ledger.Sum(Filter{Key: key}, testNow)
			if !closeTo(sum.USD, test.usd) || !closeTo(sum.MeterUSD, test.meterUSD) {
				t.Errorf("weight %v: %s has %+v", test.weight, key, sum)
			}
			if recent := ledger.Recent(key, "claude", testNow); !closeTo(recent, test.meterUSD) {
				t.Errorf("weight %v: a call of %s costs %v, want %v", test.weight, key, recent, test.meterUSD)
			}
		}
	}
}
