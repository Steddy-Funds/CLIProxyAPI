package keybudget

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	seqKey   = "seq"
	eventKey = "event:"

	statusShowsLast = 24 * time.Hour
	mergeWithin     = 10 * time.Minute
	feedFlushEvery  = time.Minute

	maxShown              = 10_000
	maxWaitingForDisk     = 1_000
	missingInARowIsTheEnd = 50
)

var ErrNoFeed = errors.New("key budgets: the event feed isn't loaded")

var ErrBadCursor = errors.New("key budgets: not a cursor of the event feed")

type EventFeed struct {
	store Store
	clock func() time.Time
	wake  chan struct{}

	flushing sync.Mutex

	mu     sync.Mutex
	loaded bool
	last   int64
	events []keptEvent
	ids    map[string]bool
	queue  []Event
	merged map[mergeKey]*mergedEvent
}

var _ Feed = (*EventFeed)(nil)

type keptEvent struct {
	V     int   `json:"v"`
	Seq   int64 `json:"seq"`
	Event Event `json:"event"`
}

type feedState struct {
	V    int   `json:"v"`
	Last int64 `json:"last"`
}

type mergeKey struct{ kind, key, provider, reason string }

type mergedEvent struct {
	last    time.Time
	waiting int64
	event   Event
}

func NewEventFeed(store Store, clock func() time.Time) *EventFeed {
	if store == nil {
		store = NoStore{}
	}
	return &EventFeed{
		store: store, clock: clock, wake: make(chan struct{}, 1),
		ids: map[string]bool{}, merged: map[mergeKey]*mergedEvent{},
	}
}

func (f *EventFeed) Run(ctx context.Context) {
	ticker := time.NewTicker(feedFlushEvery)
	defer ticker.Stop()
	failing := false
	for {
		errFlush := orWhenItPanics(ErrNoFeed, func() error { return f.Flush(context.WithoutCancel(ctx), f.clock()) })
		if errFlush != nil && !failing {
			log.Warnf("key budgets: events can't be kept, so none is shown until they can: %v", errFlush)
		}
		failing = errFlush != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-f.wake:
		}
	}
}

func (f *EventFeed) Add(event Event) {
	if event.At.IsZero() {
		event.At = f.clock()
	}
	event.At = withoutMonotonic(event.At)
	f.mu.Lock()
	f.merge(event)
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *EventFeed) merge(event Event) {
	refusedReader := event.Kind == EventChangeRefused && event.Reason == CodeNotManager
	if event.Kind != EventGuaranteedRefused && !refusedReader {
		f.enqueue(event)
		return
	}
	key := mergeKey{event.Kind, event.Key, event.Provider, event.Reason}
	group := f.merged[key]
	if group == nil {
		group = &mergedEvent{}
		f.merged[key] = group
	}
	group.waiting += eventCount(event)
	group.event = event
	if group.due(event.At) {
		f.enqueue(group.take(event.At))
	}
}

func (g *mergedEvent) due(now time.Time) bool {
	since := now.Sub(g.last)
	clockSetBack := since < 0
	return since >= mergeWithin || clockSetBack
}

func (g *mergedEvent) take(now time.Time) Event {
	event := g.event
	event.Detail = maps.Clone(event.Detail)
	if event.Detail == nil {
		event.Detail = map[string]any{}
	}
	event.Detail["count"] = g.waiting
	g.last, g.waiting = now, 0
	return event
}

func eventCount(event Event) int64 {
	switch count := event.Detail["count"].(type) {
	case int:
		return int64(max(count, 1))
	case int64:
		return max(count, 1)
	}
	return 1
}

func (f *EventFeed) enqueue(event Event) {
	if len(f.queue) >= maxWaitingForDisk {
		f.queue = f.queue[1:]
	}
	f.queue = append(f.queue, event)
}

func (f *EventFeed) Flush(ctx context.Context, now time.Time) error {
	f.flushing.Lock()
	defer f.flushing.Unlock()
	if errLoad := f.load(now); errLoad != nil {
		return errLoad
	}

	f.mu.Lock()
	for key, group := range f.merged {
		if !group.due(now) {
			continue
		}
		if group.waiting > 0 {
			f.enqueue(group.take(now))
		} else {
			delete(f.merged, key)
		}
	}
	queue, last := f.queue, f.last
	f.queue = nil
	f.mu.Unlock()

	written, errWrite := f.write(ctx, queue, last)

	f.mu.Lock()
	defer f.mu.Unlock()
	if errWrite != nil {
		f.queue = append(queue, f.queue...)
		f.queue = f.queue[max(0, len(f.queue)-maxWaitingForDisk):]
		return errWrite
	}
	f.show(written)
	f.forget(now)
	return nil
}

func (f *EventFeed) write(ctx context.Context, queue []Event, last int64) ([]keptEvent, error) {
	var written []keptEvent
	for _, event := range queue {
		if event.ID != "" && (f.has(event.ID) || slices.ContainsFunc(written, func(kept keptEvent) bool { return kept.Event.ID == event.ID })) {
			continue
		}
		last++
		if event.ID == "" {
			event.ID = neverGivenTwice(last, event.At)
		}
		event.At = *At(event.At)
		if event.Detail == nil {
			event.Detail = map[string]any{}
		}
		kept, errCopy := asStored(keptEvent{V: recordsVersion, Seq: last, Event: event})
		if errCopy != nil {
			log.Warnf("key budgets: dropped a %s event that can't be written: %v", event.Kind, errCopy)
			last--
			continue
		}
		if errSave := f.store.SaveNow(ctx, eventKey+strconv.FormatInt(last, 10), kept, keepRecords); errSave != nil {
			return nil, errSave
		}
		written = append(written, kept)
	}
	if len(written) == 0 {
		return nil, nil
	}
	return written, f.store.SaveNow(ctx, seqKey, feedState{V: recordsVersion, Last: last}, 0)
}

func neverGivenTwice(seq int64, at time.Time) string {
	return fmt.Sprintf("kb-%d-%d", seq, at.UnixMilli())
}

func asStored(event keptEvent) (keptEvent, error) {
	data, errMarshal := json.Marshal(event)
	if errMarshal != nil {
		return keptEvent{}, errMarshal
	}
	var stored keptEvent
	return stored, json.Unmarshal(data, &stored)
}

func (f *EventFeed) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ids[id]
}

func (f *EventFeed) show(events []keptEvent) {
	for _, kept := range events {
		f.events = append(f.events, kept)
		f.ids[kept.Event.ID] = true
		f.last = kept.Seq
	}
}

func (f *EventFeed) forget(now time.Time) {
	old := max(0, len(f.events)-maxShown)
	for old < len(f.events) && now.Sub(f.events[old].Event.At) > keepRecords {
		old++
	}
	for _, kept := range f.events[:old] {
		delete(f.ids, kept.Event.ID)
	}
	f.events = slices.Delete(f.events, 0, old)
}

func (f *EventFeed) load(now time.Time) error {
	f.mu.Lock()
	loaded := f.loaded
	f.mu.Unlock()
	if loaded {
		return nil
	}
	var state feedState
	found, errLoad := f.store.Load(seqKey, &state)
	if errLoad != nil {
		return errLoad
	}
	if found && state.V != recordsVersion {
		return ErrNoFeed
	}
	var events []keptEvent
	for seq, gap := state.Last, 0; found && len(events) < maxShown && gap < missingInARowIsTheEnd && seq > 0; seq-- {
		var kept keptEvent
		if ok, errEvent := f.store.Load(eventKey+strconv.FormatInt(seq, 10), &kept); errEvent != nil || !ok || kept.V != recordsVersion {
			gap++
			continue
		}
		gap = 0
		events = append(events, kept)
	}
	slices.Reverse(events)
	last := state.Last
	if !found {
		last = beyondAnyLostFeed(now)
		if errSave := f.store.SaveNow(context.Background(), seqKey, feedState{V: recordsVersion, Last: last}, 0); errSave != nil {
			return errSave
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.show(events)
	f.last, f.loaded = last, true
	return nil
}

func beyondAnyLostFeed(now time.Time) int64 { return now.UnixMilli() }

func (f *EventFeed) Page(cursor string, limit int, see func(Event) bool, now time.Time) (EventsPage, error) {
	var after int64
	if cursor != "" {
		parsed, errParse := strconv.ParseInt(cursor, 10, 64)
		if errParse != nil || parsed < 0 {
			return EventsPage{}, ErrBadCursor
		}
		after = parsed
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.loaded {
		return EventsPage{}, ErrNoFeed
	}
	if cursorOfALostFeed := after > f.last; cursorOfALostFeed {
		after = 0
	}
	page := EventsPage{Version: StatusVersion, Events: []Event{}, Next: strconv.FormatInt(f.last, 10)}
	for _, kept := range f.events {
		if kept.Seq <= after || now.Sub(kept.Event.At) > keepRecords || !see(kept.Event) {
			continue
		}
		page.Events = append(page.Events, kept.Event)
		if len(page.Events) == limit {
			page.Next = strconv.FormatInt(kept.Seq, 10)
			break
		}
	}
	return page, nil
}

func SeenBy(caller Caller) func(Event) bool {
	return func(event Event) bool {
		return caller.Role == RoleManager || namesOneKey(event.Key) && event.Key == caller.Key
	}
}

func (f *EventFeed) Describe(status *Status, now time.Time) {
	see := SeenBy(status.You)
	page, errPage := f.Page("", maxShown, func(event Event) bool {
		return now.Sub(event.At) <= statusShowsLast && see(event)
	}, now)
	if errPage != nil {
		return
	}
	status.Events, status.Next = page.Events, page.Next
}
