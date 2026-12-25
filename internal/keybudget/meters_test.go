package keybudget

import (
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type slowRates struct {
	NoRates
	entered, leave chan struct{}
	seen           [][]LoginLevels
}

func (r *slowRates) Observe(levels []LoginLevels, _ Ledger, _ time.Time) {
	r.entered <- struct{}{}
	<-r.leave
	r.seen = append(r.seen, levels)
	if len(r.seen) == 1 {
		panic("boom")
	}
}

func TestSetNeverWaitsForTheRates(t *testing.T) {
	rates := &slowRates{entered: make(chan struct{}), leave: make(chan struct{})}
	m := NewMeters(Deps{}, Neighbours{Rates: rates}, func() time.Time { return monday })
	at := func(index string) []LoginLevels { return []LoginLevels{{Index: index}} }
	m.Set(at("first"))
	<-rates.entered
	m.Set(at("second"))
	m.Set(at("third"))
	if got := m.Levels(); len(got) != 1 || got[0].Index != "third" {
		t.Fatalf("levels = %+v", got)
	}
	rates.leave <- struct{}{}
	<-rates.entered
	rates.leave <- struct{}{}
	m.WaitUntilTaught()
	if len(rates.seen) != 2 || rates.seen[1][0].Index != "third" {
		t.Fatalf("seen = %+v, want the first, whose panic ended nothing, then only the newest", rates.seen)
	}
	m.Set(nil)
	m.WaitUntilTaught()
	if m.Levels() != nil || len(rates.seen) != 2 {
		t.Fatal("off is not off")
	}
}

func TestLoginsInTheStatus(t *testing.T) {
	enabled := map[string]bool{"id-a": true, "id-c": true, "id-new": true}
	week := monday.Add(72 * time.Hour)
	a, off := claude("a"), claude("b")
	r := newRig(a, off)
	r.poll()
	m := NewMeters(Deps{Enabled: func(id string) bool { return enabled[id] }}, Neighbours{Rates: r.book}, func() time.Time { return monday })
	m.Set([]LoginLevels{
		{AuthID: "id-a", Index: "a", Provider: "claude", Masked: "a…@example.com", ReadAt: monday, FreeResets: 1, FreeUntil: week,
			Levels: []Level{{Window: Window5h, Used: 80}, {Window: Window7d, Used: 22, ResetsAt: week}}},
		{AuthID: "id-off", Index: "b", Provider: "claude", Masked: "b…@example.com", ReadAt: monday.Add(time.Minute), Levels: []Level{{Window: Window7d, Used: 5}}},
		{AuthID: "id-new", Index: "n", Provider: "claude", Masked: "n…@example.com"},
		{AuthID: "id-c", Index: "c", Provider: "codex", Masked: "c…@example.com", ReadAt: monday},
	})
	m.WaitUntilTaught()
	if got := m.ReadAt(); !got.Equal(monday) {
		t.Errorf("read at %s, want the newest of the enabled ones", got)
	}
	write := func(now time.Time) string {
		data, err := json.Marshal(m.Logins("claude", now))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(data), `"held_percent":null,"cushion_percent":null,`, "")
	}
	want := `[{"login":"a…@example.com","index":"a","used_percent":22,"resets_at":"2026-01-08T09:00:00Z","enabled":true,"free_resets":1,"free_reset_expires_at":"2026-01-08T09:00:00Z","usd_per_percent":15,"outside_use":0},` +
		`{"login":"b…@example.com","index":"b","used_percent":5,"resets_at":null,"enabled":false,"free_resets":0,"free_reset_expires_at":null,"usd_per_percent":15,"outside_use":0},` +
		`{"login":"n…@example.com","index":"n","used_percent":null,"resets_at":null,"enabled":true,"free_resets":null,"free_reset_expires_at":null,"usd_per_percent":null,"outside_use":null}]`
	if got := write(monday.Add(time.Minute)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := write(monday.Add(2 * time.Hour)); strings.Contains(got, `"used_percent":22`) || !strings.Contains(got, `"usd_per_percent":15`) {
		t.Errorf("stale levels are shown as current: %s", got)
	}
}

func TestCheckInTheStatus(t *testing.T) {
	data, err := json.Marshal([]*ErrorCheck{
		CheckState{Blocks: 3, Good: 2, Needed: 9, Margin: 1.5, OutsideUse: 1}.Status(),
		CheckState{Blocks: 10, Good: 8, Needed: 9, Margin: 1.5, MarginThatPasses: 1.75, FailingSince: monday}.Status(),
	})
	want := `[{"good":2,"blocks":3,"needed":9,"margin":1.5,"margin_that_passes":null,"failing_since":null,"outside_use":1},` +
		`{"good":8,"blocks":10,"needed":9,"margin":1.5,"margin_that_passes":1.75,"failing_since":"2026-01-05T09:00:00Z","outside_use":0}]`
	if err != nil || string(data) != want {
		t.Errorf("got %s %v\nwant %s", data, err, want)
	}
}
