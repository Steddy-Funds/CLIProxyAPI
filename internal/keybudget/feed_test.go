package keybudget

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type feedBench struct {
	t     *testing.T
	store *diskStore
	now   time.Time
	feed  *EventFeed
}

func newFeedBench(t *testing.T) *feedBench {
	b := &feedBench{t: t, store: newDiskStore(), now: noon}
	b.start()
	return b
}

func (b *feedBench) start() {
	b.feed = NewEventFeed(b.store, func() time.Time { return b.now })
	b.flush()
}

func (b *feedBench) flush() {
	b.t.Helper()
	if errFlush := b.feed.Flush(b.t.Context(), b.now); errFlush != nil {
		b.t.Fatal(errFlush)
	}
}

func everything(Event) bool { return true }

func (b *feedBench) page(after string, limit int) EventsPage {
	b.t.Helper()
	page, errPage := b.feed.Page(after, limit, everything, b.now)
	if errPage != nil {
		b.t.Fatal(errPage)
	}
	return page
}

func TestEventsKeepTheirIDsAndOrderAcrossRestarts(t *testing.T) {
	b := newFeedBench(t)
	if empty := b.page("", 10); len(empty.Events) != 0 || empty.Next == "" {
		t.Errorf("empty: %+v", empty)
	}
	for i := range 7 {
		b.now = b.now.Add(time.Second)
		b.feed.Add(Event{Kind: EventRedemption, Provider: "claude", Reason: "attempted", Detail: map[string]any{"attempt": i, "login": "a…@example.com"}})
	}
	b.feed.Add(Event{ID: "mine", Kind: EventChange, Detail: map[string]any{"change": Change{ID: "x", Value: 5.5}}})
	if got := len(b.page("", 10).Events); got != 0 {
		t.Errorf("%d events shown before they are on the disk", got)
	}
	b.flush()
	text := func(page EventsPage) string {
		data, errMarshal := json.Marshal(page)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		return string(data)
	}
	before := b.page("", 100)
	if len(before.Events) != 8 || before.Events[7].ID != "mine" {
		t.Fatalf("events: %s", text(before))
	}
	b.store.kill()
	b.start()
	if after := b.page("", 100); text(after) != text(before) {
		t.Errorf("a restart changed the feed\n got %s\nwant %s", text(after), text(before))
	}
	toldAgainAfterACrash := Event{ID: "mine", Kind: EventChange}
	b.feed.Add(toldAgainAfterACrash)
	b.flush()
	var ids []string
	cursor := ""
	for range 4 {
		page := b.page(cursor, 3)
		for _, event := range page.Events {
			ids = append(ids, event.ID)
		}
		cursor = page.Next
	}
	slices.Sort(ids)
	if len(ids) != 8 || len(slices.Compact(ids)) != 8 {
		t.Errorf("read by the cursor: %v", ids)
	}
	for _, wrong := range []string{"x", "-1", "1.5"} {
		if _, errPage := b.feed.Page(wrong, 3, everything, b.now); !errors.Is(errPage, ErrBadCursor) {
			t.Errorf("cursor %q: %v", wrong, errPage)
		}
	}
}

func TestALostFeedGivesNoIDOrCursorTwice(t *testing.T) {
	b := newFeedBench(t)
	b.feed.Add(Event{Kind: EventRedemption})
	b.flush()
	old := b.page("", 1)
	b.store = newDiskStore()
	b.now = b.now.Add(time.Hour)
	b.start()
	b.feed.Add(Event{Kind: EventRedemption})
	b.flush()
	fresh := b.page(old.Next, 10)
	if len(fresh.Events) != 1 || fresh.Events[0].ID == old.Events[0].ID {
		t.Errorf("after the old cursor: %+v", fresh)
	}
	if beyond := b.page("99999999999999999", 10); len(beyond.Events) != 1 {
		t.Errorf("a cursor from a newer feed: %+v", beyond)
	}
}

func TestAStoreSetBackToAnEarlierCopyGivesNoIDTwice(t *testing.T) {
	b := newFeedBench(t)
	told := map[string]int{}
	addThree := func(reason string) {
		for range 3 {
			b.now = b.now.Add(time.Millisecond)
			b.feed.Add(Event{Kind: EventRedemption, Reason: reason})
		}
		b.flush()
		for _, event := range b.page("", 100).Events {
			if event.Reason == reason {
				told[event.ID]++
			}
		}
	}
	addThree("kept in the copy")
	earlierCopy := maps.Clone(b.store.disk)
	addThree("lost with the volume")
	b.store = newDiskStore()
	b.store.disk = earlierCopy
	b.start()
	addThree("after the copy is back")
	if len(told) != 9 {
		t.Errorf("9 events have %d ids: %v", len(told), told)
	}
}

func TestEventsWaitForTheDisk(t *testing.T) {
	b := newFeedBench(t)
	b.store.failSave = errors.New("disk full")
	b.feed.Add(Event{Kind: EventRedemption, Reason: "worked"})
	if b.feed.Flush(t.Context(), b.now) == nil {
		t.Fatal("no error")
	}
	if len(b.page("", 10).Events) != 0 {
		t.Error("shown though a restart would take it back")
	}
	b.store.failSave = nil
	b.flush()
	if kept := b.page("", 10).Events; len(kept) != 1 || kept[0].Reason != "worked" {
		t.Errorf("after the disk is back: %+v", kept)
	}
	b.store.failSave = errors.New("disk full")
	for range 3 * maxWaitingForDisk {
		b.feed.Add(Event{Kind: EventRedemption, Reason: "failed"})
	}
	b.store.failSave = nil
	b.flush()
	if got := len(b.page("", 5000).Events); got != 1+maxWaitingForDisk {
		t.Errorf("%d events", got)
	}

	b.store.failLoad = errors.New("unreadable")
	broken := NewEventFeed(b.store, func() time.Time { return b.now })
	broken.Add(Event{Kind: EventRedemption})
	if broken.Flush(t.Context(), b.now) == nil {
		t.Error("a feed that can't be read starts anew")
	}
	if _, errPage := broken.Page("", 1, everything, b.now); !errors.Is(errPage, ErrNoFeed) {
		t.Errorf("page: %v", errPage)
	}
	status := &Status{}
	broken.Describe(status, b.now)
	if status.Events != nil {
		t.Error("the status claims there were no events")
	}
}

func TestRefusalsBecomeOneEventInTenMinutes(t *testing.T) {
	b := newFeedBench(t)
	refuse := func(key, reason string, detail map[string]any) {
		b.feed.Add(Event{Kind: EventGuaranteedRefused, Key: key, Provider: "claude", Reason: reason, Detail: detail})
	}
	shared := map[string]any{"note": "the caller's own"}
	refuse("owner", "hold", shared)
	for range 9 {
		refuse("owner", "hold", nil)
	}
	refuse("owner", "hold", map[string]any{"count": 5})
	refuse("owner", "empty", nil)
	refuse("production", "hold", nil)
	b.flush()
	counts := func() (all []string) {
		for _, event := range b.page("", 100).Events {
			all = append(all, fmt.Sprint(event.Key, " ", event.Reason, " ", event.Detail["count"]))
		}
		return all
	}
	want := []string{"owner hold 1", "owner empty 1", "production hold 1"}
	if got := counts(); !slices.Equal(got, want) {
		t.Errorf("at once: %v", got)
	}
	b.now = b.now.Add(9 * time.Minute)
	b.flush()
	if got := counts(); !slices.Equal(got, want) {
		t.Errorf("within the ten minutes: %v", got)
	}
	b.now = b.now.Add(time.Minute)
	b.flush()
	want = append(want, "owner hold 14")
	if got := counts(); !slices.Equal(got, want) {
		t.Errorf("after them: %v", got)
	}
	if len(shared) != 1 {
		t.Error("the caller's detail was changed")
	}

}

func TestAReaderCantFillTheFeedAndAManagersRefusalsAreToldOneByOne(t *testing.T) {
	b := newFeedBench(t)
	for i := range 100 {
		b.feed.Add(changeRefused("swarm", "t", refuseAs(CodeNotManager)))
		if i < 3 {
			b.feed.Add(changeRefused("manager", "t", refuseAs(CodeTooLong)))
		}
	}
	b.flush()
	if got := len(b.page("", 500).Events); got != 4 {
		t.Errorf("%d events", got)
	}
}

func refuseAs(code string) *APIError { return refuse(code, "no") }

func TestOldEventsGoAndReadersSeeTheirOwn(t *testing.T) {
	b := newFeedBench(t)
	add := func(key string) {
		b.feed.Add(Event{Kind: EventChange, Key: key})
		b.flush()
	}
	add("swarm")
	b.now = b.now.Add(20 * 24 * time.Hour)
	add("swarm")
	add("pods")
	add("")
	reader := &Status{You: Caller{Key: "swarm", Role: RoleReader}}
	b.feed.Describe(reader, b.now)
	manager := &Status{You: Caller{Key: "manager", Role: RoleManager}}
	b.feed.Describe(manager, b.now)
	if len(reader.Events) != 1 || len(manager.Events) != 3 || reader.Next != manager.Next {
		t.Errorf("last day: %d for the reader, %d for the manager", len(reader.Events), len(manager.Events))
	}
	nobody, errPage := b.feed.Page("", 10, SeenBy(Caller{Role: RoleReader}), b.now)
	if errPage != nil || len(nobody.Events) != 0 {
		t.Errorf("without a name: %+v", nobody)
	}
	b.now = b.now.Add(16 * 24 * time.Hour)
	if got := len(b.page("", 10).Events); got != 3 {
		t.Errorf("%d events of 35 days", got)
	}
	b.flush()
	if got := len(b.feed.events); got != 3 {
		t.Errorf("%d kept", got)
	}
}
