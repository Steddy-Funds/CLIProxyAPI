package usagehistory

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func claudeWindows(week string, weekEnds time.Time, fiveHours string, fiveHoursEnd time.Time) reply {
	answer := claudeAnswer(week, weekEnds)
	if fiveHours != "" {
		answer.body = strings.Replace(answer.body, `"five_hour":null`,
			`"five_hour":{"utilization":`+fiveHours+`,"resets_at":"`+fiveHoursEnd.Format(time.RFC3339)+`"}`, 1)
	}
	return answer
}

func levelOf(t *testing.T, p *poller, index string) keybudget.LoginLevels {
	t.Helper()
	for _, login := range p.levels() {
		if login.Index == index {
			return login
		}
	}
	t.Fatalf("no login %s in %+v", index, p.levels())
	return keybudget.LoginLevels{}
}

func text(login keybudget.LoginLevels) string {
	var out []string
	for _, level := range login.Levels {
		out = append(out, fmt.Sprintf("%s=%v@%s", level.Window, level.Used, level.ResetsAt.Format("0215")))
	}
	return strings.Join(out, " ")
}

func freeResetsOf(login keybudget.LoginLevels) string {
	if !login.FreeResetsKnown {
		return "unknown"
	}
	return fmt.Sprint(login.FreeResets)
}

func TestZeroFreeResetsAreKnownAndLeaveRoutingAlone(t *testing.T) {
	codexHeaders := func(observedAt time.Time) coreauth.QuotaState {
		return coreauth.QuotaState{ObservedAt: observedAt, Signals: map[string]string{
			"X-Codex-Primary-Used-Percent": "50", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1767873600",
		}}
	}
	claudeHeadersAt := func(observedAt time.Time) coreauth.QuotaState { return claudeHeaders("0.5", "1767873600", observedAt) }
	for name, tc := range map[string]struct {
		provider string
		answer   reply
		headers  func(time.Time) coreauth.QuotaState
		shown    string
		routed   bool
	}{
		"Claude, none left":    {"claude", claudeResets(grants(redeemedGrant)), claudeHeadersAt, "0", false},
		"Claude, not eligible": {"claude", claudeResets(`{"eligible":false,"grants":[]}`), claudeHeadersAt, "0", false},
		"Claude, one left":     {"claude", claudeResets(grants(usableGrant)), claudeHeadersAt, "1", true},
		"Claude, not told":     {"claude", claudeResets(""), claudeHeadersAt, "unknown", false},
		"Codex, none left":     {"codex", codexResets(`{"available_count":0}`), codexHeaders, "0", false},
		"Codex, two left":      {"codex", codexResets(`{"available_count":2}`), codexHeaders, "2", true},
		"Codex, not told":      {"codex", codexResets(""), codexHeaders, "unknown", false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(login(tc.provider, "a"))
			w.replies["a"] = tc.answer
			dir := t.TempDir()
			p := w.open(t, dir)
			expect := func(when string, p *poller, shown string, routed bool) {
				t.Helper()
				if got := freeResetsOf(levelOf(t, p, "a")); got != shown {
					t.Errorf("%s: free resets %s, want %s", when, got, shown)
				}
				free, published := p.freeResets()["a"]
				if published != routed || routed && !free.ReadAt.Equal(t0) {
					t.Errorf("%s: routing gets %v %+v, want %v from the first read", when, published, free, routed)
				}
			}
			w.tick(p, 0)
			expect("read", p, tc.shown, tc.routed)
			for range 3 {
				w.auths[0].Quota = tc.headers(w.now.Add(5*time.Minute - time.Second))
				w.tick(p, 5*time.Minute)
			}
			if w.calls["a"] != 1 || len(all(t, p.store, KindReading)) != 4 {
				t.Fatalf("%d endpoint reads, %d readings: the headers weren't used", w.calls["a"], len(all(t, p.store, KindReading)))
			}
			expect("after readings from headers", p, tc.shown, tc.routed)

			restarted := w.open(t, dir)
			w.now = t0.Add(time.Hour)
			expect("an hour old", restarted, tc.shown, tc.routed)
			w.now = w.now.Add(time.Second)
			expect("too old", restarted, "unknown", tc.routed)

			w.now = t0.Add(15 * time.Minute)
			w.replies["a"] = reply{status: http.StatusInternalServerError}
			w.tick(p, 15*time.Minute)
			expect("after a gap", p, "unknown", false)
		})
	}
}

func TestAnAnswerThatDoesNotTellFreeResetsTakesAZeroBack(t *testing.T) {
	for provider, answers := range map[string][2]reply{
		"claude": {claudeResets(grants(redeemedGrant)), claudeResets("")},
		"codex":  {codexResets(`{"available_count":0}`), codexResets("")},
	} {
		w := newWorld(login(provider, "a"))
		p := w.open(t, t.TempDir())
		for i, want := range []string{"0", "unknown"} {
			w.replies["a"] = answers[i]
			w.tick(p, 5*time.Minute)
			if got := freeResetsOf(levelOf(t, p, "a")); got != want {
				t.Errorf("%s: free resets %s after answer %d, want %s", provider, got, i+1, want)
			}
		}
	}
}

func TestLevelsListEverySubscriptionLogin(t *testing.T) {
	off, keyed := login("claude", "b-off"), login("claude", "keyed")
	off.Disabled = true
	keyed.Metadata, keyed.Attributes = nil, map[string]string{"api_key": "secret-api-key"}
	w := newWorld(login("codex", "d"), login("claude", "c"), off, keyed, login("claude", "a"), login("antigravity", "e"), login("cursor", "f"))
	week := t0.Add(72 * time.Hour)
	w.replies["a"] = claudeWindows("22", week, "7", t0.Add(3*time.Hour))
	w.replies["a"] = reply{status: 200, body: strings.TrimSuffix(w.replies["a"].body, "}") + `,"cedar_ember":` + grants(endingAt(`"2026-01-20T00:00:00Z"`)) + `}`}
	w.replies["c"] = reply{status: http.StatusInternalServerError}
	w.replies["d"] = reply{status: 200, body: `{"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_at":1767900000}}}`}
	w.replies["e"] = reply{status: 200, body: `{"buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"` + week.Format(time.RFC3339) + `"}]}`}
	p := w.open(t, t.TempDir())
	w.tick(p, 5*time.Minute)

	var got []string
	for _, login := range p.levels() {
		got = append(got, strings.TrimSpace(fmt.Sprintf("%s %s %s read=%v free=%s %s", login.Provider, login.Index, login.Masked, !login.ReadAt.IsZero(), freeResetsOf(login), text(login))))
	}
	want := []string{
		"antigravity e e…@example.com read=true free=unknown",
		"claude a a…@example.com read=true free=1 5h=7@0515 7d=22@0812",
		"claude b-off b…@example.com read=false free=unknown",
		"claude c c…@example.com read=false free=unknown",
		"codex d d…@example.com read=true free=unknown 7d=40@0819",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if a := levelOf(t, p, "a"); !a.ReadAt.Equal(w.now) || !a.FreeUntil.Equal(time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)) || a.AuthID != "a" {
		t.Errorf("a = %+v", a)
	}
	if w.calls["b-off"]+w.calls["keyed"] != 0 {
		t.Error("a login that isn't polled was read")
	}
}

func TestNoFullEmailLeaves(t *testing.T) {
	long := login("claude", "long")
	long.Metadata["email"] = strings.Repeat("x", 300) + "@example.com"
	none := login("claude", "none")
	delete(none.Metadata, "email")
	for name, tc := range map[string]struct {
		auth  *coreauth.Auth
		email string
		want  string
	}{
		"email":          {login("claude", "i"), "someone@example.com", "s…@example.com"},
		"one letter":     {login("claude", "i"), "s@example.com", "s…@example.com"},
		"two at signs":   {login("claude", "i"), "some@one@example.com", "s…@example.com"},
		"no local part":  {login("claude", "i"), "@example.com", "…@example.com"},
		"not an email":   {login("claude", "i"), "someone", "s…"},
		"beyond ASCII":   {login("claude", "i"), "émile@example.com", "é…@example.com"},
		"too long to be": {long, "", "long"},
		"no email":       {none, "", "none"},
	} {
		if tc.email != "" {
			tc.auth.Metadata["email"] = tc.email
		}
		w := newWorld(tc.auth)
		if got := w.open(t, t.TempDir()).levels()[0].Masked; got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestADisabledLoginKeepsItsLastReading(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeAnswer("30", t0.Add(72*time.Hour))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	w.auths[0].Disabled = true
	w.tick(p, 10*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "7d=30@0812" || !got.ReadAt.Equal(t0) {
		t.Fatalf("while disabled = %+v", got)
	}
	w.auths[0].Disabled = false
	w.replies["a"] = claudeAnswer("31", t0.Add(72*time.Hour))
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "7d=31@0812" || !got.ReadAt.Equal(w.now) {
		t.Fatalf("enabled again = %+v", got)
	}
}

func TestLevelsAreOfTheAccountThatWasRead(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(redeemedGrant))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	if got := freeResetsOf(levelOf(t, p, "a")); got != "0" {
		t.Fatalf("the first account's free resets = %s", got)
	}
	w.auths[0].Metadata["email"] = "other@example.com"
	if got := levelOf(t, p, "a"); len(got.Levels) != 0 || !got.ReadAt.IsZero() || got.FreeResetsKnown || got.Masked != "o…@example.com" {
		t.Fatalf("another account's level: %+v", got)
	}
	w.replies["a"] = claudeAnswer("10", t0.Add(90*time.Hour))
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "7d=10@0906" || !got.RefilledAt.IsZero() {
		t.Fatalf("the new account = %+v: a lower level of another account is no refill", got)
	}
}

func TestEarlyRefillsReachTheBudgets(t *testing.T) {
	due := t0.Add(72 * time.Hour)
	for name, tc := range map[string]struct {
		then    reply
		after   time.Duration
		refills bool
	}{
		"same reset time":      {claudeAnswer("1", due), 5 * time.Minute, true},
		"new reset time":       {claudeAnswer("0", due.Add(48*time.Hour)), 5 * time.Minute, true},
		"scheduled":            {claudeAnswer("1", due.Add(168*time.Hour)), 73 * time.Hour, false},
		"a recount":            {claudeAnswer("89", due), 5 * time.Minute, false},
		"only a model's limit": {reply{status: 200, body: strings.Replace(claudeAnswer("90", due).body, "{", `{"seven_day_opus":{"utilization":0,"resets_at":null},`, 1)}, 5 * time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(login("claude", "a"))
			w.replies["a"] = reply{status: 200, body: strings.Replace(claudeAnswer("90", due).body, "{", `{"seven_day_opus":{"utilization":50,"resets_at":null},`, 1)}
			dir := t.TempDir()
			p := w.open(t, dir)
			w.tick(p, 0)
			w.replies["a"] = tc.then
			w.tick(p, tc.after)
			seen := w.now
			if got := levelOf(t, p, "a").RefilledAt; got.Equal(seen) != tc.refills || got.IsZero() == tc.refills {
				t.Fatalf("refilled at %s, want %v at %s", got, tc.refills, seen)
			}
			w.tick(p, 5*time.Minute)
			for _, p := range []*poller{p, w.open(t, dir)} {
				if got := levelOf(t, p, "a").RefilledAt; got.Equal(seen) != tc.refills {
					t.Fatalf("later, or after a restart: refilled at %s, want %s", got, seen)
				}
			}
		})
	}
}

func TestAFullDiskDoesNotLookLikeDeadLogins(t *testing.T) {
	due := t0.Add(72 * time.Hour)
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeAnswer("90", due)
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	broken := func() {
		if p.store.file != nil {
			_ = p.store.file.Close()
		}
	}
	w.replies["a"] = claudeAnswer("1", due)
	broken()
	w.tick(p, 5*time.Minute)
	refilled := w.now
	if got := levelOf(t, p, "a"); !p.failing || text(got) != "7d=1@0812" || !got.ReadAt.Equal(refilled) || !got.RefilledAt.Equal(refilled) {
		t.Fatalf("failing = %v, level = %+v", p.failing, got)
	}
	w.replies["a"] = claudeAnswer("2", due)
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); p.failing || text(got) != "7d=2@0812" || !got.RefilledAt.Equal(refilled) {
		t.Fatalf("failing = %v, level = %+v", p.failing, got)
	}
	if events := summary(all(t, p.store)); events != "early 7d" {
		t.Fatalf("events = %s", events)
	}
}

func TestAWindowThatIsGoneIsNoLevel(t *testing.T) {
	week := t0.Add(72 * time.Hour)
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeWindows("20", week, "50", t0.Add(4*time.Hour))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	if got := text(levelOf(t, p, "a")); got != "5h=50@0516 7d=20@0812" {
		t.Fatal(got)
	}
	w.auths[0].Quota = claudeHeaders("0.21", fmt.Sprint(week.Unix()), t0.Add(4*time.Minute))
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "5h=50@0516 7d=21@0812" || !got.ReadAt.Equal(t0) {
		t.Fatalf("levels = %+v", got)
	}
	w.replies["a"] = claudeAnswer("22", week)
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "7d=22@0812" || !got.ReadAt.Equal(w.now) {
		t.Fatalf("levels = %+v", got)
	}
}

func TestHeadersThatContradictSetNoLevel(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeAnswer("20", t0.Add(72*time.Hour))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	w.auths[0].Quota = claudeHeaders("0.02", fmt.Sprint(t0.Add(200*time.Hour).Unix()), t0.Add(4*time.Minute))
	w.replies["a"] = reply{status: http.StatusInternalServerError}
	w.tick(p, 5*time.Minute)
	if got := levelOf(t, p, "a"); text(got) != "7d=20@0812" || !got.ReadAt.Equal(t0) {
		t.Fatalf("levels = %+v", got)
	}
}

func TestPollingAndFreeResetsSurviveAPanicInTheBudgets(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(usableGrant))
	deps := w.deps()
	var free []int
	var levels [][]keybudget.LoginLevels
	deps.SetFreeResets = func(resets map[string]coreauth.FreeReset) { free = append(free, len(resets)) }
	deps.SetLevels = func(got []keybudget.LoginLevels) { levels = append(levels, got); panic("boom") }
	polled := make(chan struct{})
	polls := 0
	deps.wait = func(ctx context.Context, d time.Duration) bool {
		if polls++; polls <= 3 {
			w.now = w.now.Add(d)
			return true
		}
		close(polled)
		<-ctx.Done()
		return false
	}
	r := NewRecorder(deps)
	r.Apply(&Settings{Dir: t.TempDir(), MaxBytes: testCap, Interval: 5 * time.Minute})
	<-polled
	r.mu.Lock()
	stale := r.run
	r.mu.Unlock()
	if errShutdown := r.Shutdown(context.Background()); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if fmt.Sprint(free) != "[0 1 1 1 0]" || w.calls["a"] != 3 {
		t.Fatalf("free resets %v in %d reads", free, w.calls["a"])
	}
	if len(levels) != 5 || len(levels[0]) != 1 || len(levels[0][0].Levels) != 0 || text(levels[3][0]) != "7d=50@0812" || levels[4] != nil {
		t.Fatalf("levels = %+v, want a login without one, three polls, then nil for off", levels)
	}
	r.publishLevels(stale, &poller{deps: r.deps})
	if len(levels) != 5 {
		t.Fatal("a stopped run published")
	}
}

func TestAPreviewOfTheNextStateLeavesTheLevelsAlone(t *testing.T) {
	reading := func(used float64, at time.Time) Record {
		return Record{Kind: KindReading, Source: SourceEndpoint, Login: "a", At: at, ObservedAt: at, Windows: []Window{{Name: keybudget.Window7d, UsedPercent: used}}}
	}
	state := &loginState{}
	state.advance(reading(20, t0))
	next := state.after([]Record{reading(30, t0.Add(time.Minute))})
	if was, is := state.meters.windows[keybudget.Window7d].used, next.meters.windows[keybudget.Window7d].used; was != 20 || is != 30 {
		t.Fatalf("the state shows %v and the preview %v", was, is)
	}
}

func TestShutdownWithNoTimeLeftSeesALogReleasedBefore(t *testing.T) {
	w := newWorld()
	r := NewRecorder(w.deps())
	r.Apply(&Settings{Dir: t.TempDir(), MaxBytes: testCap, Interval: 5 * time.Minute})
	if errShutdown := r.Shutdown(context.Background()); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	usedUp, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		if errShutdown := r.Shutdown(usedUp); errShutdown != nil {
			t.Fatal(errShutdown)
		}
	}
}
