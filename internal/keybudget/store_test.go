package keybudget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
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
