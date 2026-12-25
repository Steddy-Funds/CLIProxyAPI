package keybudget

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestSavedValueIsReadBackBeforeAndAfterItIsWritten(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	store := storeOn(client)
	store.Save("spare", map[string]int{"n": 1}, 0)
	var got map[string]int
	if found, err := store.Load("spare", &got); err != nil || !found || got["n"] != 1 || len(client.sets) != 0 {
		t.Fatalf("before the write: %v %v %v, wrote %v", got, found, err, client.sets)
	}
	if err := store.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	got = nil
	if found, err := storeOn(client).Load("spare", &got); err != nil || !found || got["n"] != 1 {
		t.Fatalf("after the write: %v %v %v", got, found, err)
	}
	if found, err := store.Load("nothing", &got); found || err != nil {
		t.Errorf("a value nobody wrote: %v %v", found, err)
	}
	raw, _, err := client.KVGet(ctx, "kb:v1:spare")
	if err != nil || ojson.GetBytes(raw, "v").Int() != 1 {
		t.Errorf("stored as %s, %v", raw, err)
	}
}

func TestSaveNowIsOnDiskWhenItReturns(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	store := storeOn(client)
	store.Save("day", 1, 0)
	if err := store.SaveNow(ctx, "day", 2, time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(client.sets) != 1 || client.synced != 1 {
		t.Errorf("wrote %v, synced %d times", client.sets, client.synced)
	}
	if err := store.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var day int
	if _, err := store.Load("day", &day); err != nil || day != 2 {
		t.Errorf("an older Save replaced it: %d, %v", day, err)
	}
	client.setErr = errors.New("disk full")
	if store.SaveNow(ctx, "day", 3, 0) == nil {
		t.Error("a failed write says it is on disk")
	}
	if storeOn(nil).SaveNow(ctx, "day", 3, 0) == nil {
		t.Error("a store that is off says it is on disk")
	}
}

func TestSaveDuringSaveNowIsNotLost(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	store := storeOn(client)
	client.onWrite = func() {
		client.onWrite = nil
		store.Save("day", 2, 0)
	}
	if err := store.SaveNow(ctx, "day", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var day int
	if _, err := store.Load("day", &day); err != nil || day != 2 {
		t.Errorf("the newer value is lost: %d, %v", day, err)
	}
}

func TestFlushKeepsWhatItCouldNotWrite(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	store := storeOn(client)
	store.Save("a", 1, 0)
	client.setErr = errors.New("disk full")
	if store.Flush(ctx) == nil {
		t.Fatal("a failed write passed")
	}
	client.setErr = nil
	if err := store.Flush(ctx); err != nil || len(client.sets) != 1 {
		t.Errorf("wrote %v, %v", client.sets, err)
	}
}

func storedDay(t *testing.T, client *flakyClient) int {
	t.Helper()
	var day int
	if found, err := storeOn(client).Load("day", &day); err != nil || !found {
		t.Fatalf("found %v, %v", found, err)
	}
	return day
}

func TestSaveNowWinsOverTheBatchBeforeIt(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	store := storeOn(client)
	store.Save("day", 1, 0)
	if err := store.SaveNow(ctx, "day", 2, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if day := storedDay(t, client); day != 2 {
		t.Errorf("queued before: %d", day)
	}

	hangs, goOn := make(chan struct{}), make(chan struct{})
	client.onWrite = sync.OnceFunc(func() { close(hangs); <-goOn })
	store.Save("day", 3, 0)
	batch, now := make(chan error, 1), make(chan error, 1)
	go func() { batch <- store.Flush(ctx) }()
	<-hangs
	go func() { now <- store.SaveNow(ctx, "day", 4, 0) }()
	close(goOn)
	if err := errors.Join(<-batch, <-now, store.Flush(ctx)); err != nil {
		t.Fatal(err)
	}
	if day := storedDay(t, client); day != 4 {
		t.Errorf("batch under way: %d", day)
	}
}

func TestNothingACallNeedsWaitsForAHangingDisk(t *testing.T) {
	client, ctx := openStore(t), context.Background()
	budgets := newBudgets(Deps{}, storeOn(client), func() time.Time { return testNow })
	budgets.state.Store(&state{block: testBlock(""), zone: time.UTC})
	if err := budgets.ledger.Load(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	record := usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: usage.Detail{InputTokens: 1000}}
	writes := map[string]func(){
		"a batch":    func() { _ = budgets.store.Flush(ctx) },
		"SaveNow":    func() { _ = budgets.store.SaveNow(ctx, "other", 1, 0) },
		"the ledger": func() { _ = budgets.ledger.flush(ctx, testNow) },
	}
	for name, write := range writes {
		budgets.store.Save("day", 0, 0)
		budgets.HandleUsage(ctx, record)
		hangs, goOn, written := make(chan struct{}), make(chan struct{}), make(chan struct{})
		client.onWrite = sync.OnceFunc(func() { close(hangs); <-goOn })
		go func() { write(); close(written) }()
		<-hangs
		served := make(chan struct{})
		go func() {
			defer close(served)
			var day int
			budgets.store.Save("day", 7, 0)
			if found, err := budgets.store.Load("day", &day); !found || err != nil || day != 7 {
				t.Errorf("%s: read %d, %v, %v", name, day, found, err)
			}
			budgets.Settle("k", nil, nil)
			budgets.HandleUsage(ctx, record)
			budgets.ledger.Sum(Filter{}, testNow)
			budgets.ledger.Recent("other", "claude", testNow)
			budgets.Report("manager")
		}()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Fatalf("something waits for %s", name)
		}
		close(goOn)
		<-written
	}
}
