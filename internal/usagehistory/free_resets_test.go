package usagehistory

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	usableGrant   = `{"id":"grant-a","label":"A","type":"weekly","clears":["seven_day","seven_day_overage_included","seven_day_oauth_apps","seven_day_cowork"],"resets_total":1,"resets_left":1,"starts_at":"2026-01-01T00:00:00Z","ends_at":null,"paused":false,"usable_now":true,"use_requires_limit":false,"unavailable_reason":null}`
	redeemedGrant = `{"id":"grant-b","label":"B","type":"weekly","clears":["seven_day"],"resets_total":1,"resets_left":0,"starts_at":"2026-01-01T00:00:00Z","ends_at":null,"paused":false,"usable_now":false,"use_requires_limit":false,"unavailable_reason":"used"}` // Its name says more than it does: it leaves the week as it is.
	fullGrant     = `{"id":"grant-c","label":"C","type":"full","clears":["seven_day_overage_included"],"resets_total":1,"resets_left":1,"starts_at":"2026-01-01T00:00:00Z","ends_at":"2027-03-01T00:00:00Z","paused":false,"usable_now":true,"use_requires_limit":false,"unavailable_reason":null}`
)

func grants(list ...string) string {
	return `{"eligible":true,"paused_held":false,"cooldown_until":null,"next_grant_id":"grant-a","grants":[` + strings.Join(list, ",") + `]}`
}

func clearing(clears string) string {
	return strings.Replace(fullGrant, `["seven_day_overage_included"]`, clears, 1)
}

func endingAt(at string) string {
	return strings.Replace(usableGrant, `"ends_at":null`, `"ends_at":`+at, 1)
}

// claudeResets answers with a week at 50% and the block, which is left out when empty.
func claudeResets(block string) reply {
	answer := claudeAnswer("50", t0.Add(72*time.Hour))
	if block != "" {
		answer.body = strings.TrimSuffix(answer.body, "}") + `,"cedar_ember":` + block + `}`
	}
	return answer
}

func codexResets(block string) reply {
	body := `{"rate_limit":{"primary_window":{"used_percent":50,"limit_window_seconds":604800,"reset_at":1767873600}}`
	if block != "" {
		body += `,"rate_limit_reset_credits":` + block
	}
	return reply{status: http.StatusOK, body: body + `}`}
}

func TestFreeResetsOfAnAnswer(t *testing.T) {
	const unknown = "unknown"
	for _, tc := range []struct {
		name, provider string
		answer         reply
		want           string
	}{
		{"one of two redeemed", "claude", claudeResets(grants(usableGrant, redeemedGrant)), "1"},
		{"the latest expiry", "claude", claudeResets(grants(endingAt(`"2026-01-09T00:00:00Z"`), endingAt(`"2026-01-20T10:00:00.4+00:00"`))), "2 until 2026-01-20T10:00:00Z"},
		{"one expires and one never does", "claude", claudeResets(grants(usableGrant, endingAt(`"2026-01-09T00:00:00Z"`))), "2"},
		{"never expires, whatever the order", "claude", claudeResets(grants(endingAt(`"2026-01-09T00:00:00Z"`), usableGrant)), "2"},
		{"one that never expires is redeemed", "claude", claudeResets(grants(redeemedGrant, endingAt(`"2026-01-09T00:00:00Z"`))), "1 until 2026-01-09T00:00:00Z"},
		{"the last moment a log line can hold", "claude", claudeResets(grants(endingAt(`"9999-12-31T23:59:59.999Z"`))), "1 until 9999-12-31T23:59:59Z"},
		{"one that leaves the week as it is", "claude", claudeResets(grants(fullGrant)), "0"},
		{"beside one that clears the week", "claude", claudeResets(grants(fullGrant, endingAt(`"2026-01-09T00:00:00Z"`))), "1 until 2026-01-09T00:00:00Z"},
		{"clears the week, whatever its type", "claude", claudeResets(grants(clearing(`["seven_day_cowork","seven_day"]`))), "1 until 2027-03-01T00:00:00Z"},
		{"what it clears is missing or malformed", "claude", claudeResets(grants(strings.Replace(fullGrant, `"clears"`, `"cleared"`, 1),
			clearing(`null`), clearing(`[]`), clearing(`"seven_day"`), clearing(`{"seven_day":true}`), clearing(`[["seven_day"],7,null]`), clearing(`{"a":"seven_day"}`))), "0"},
		{"both redeemed", "claude", claudeResets(grants(redeemedGrant, redeemedGrant)), "0"},
		{"a redeemed grant's expiry says nothing", "claude", claudeResets(grants(strings.Replace(redeemedGrant, `"ends_at":null`, `"ends_at":"2026-01-20T00:00:00Z"`, 1))), "0"},
		{"no grants", "claude", claudeResets(grants()), "0"},
		{"expired", "claude", claudeResets(grants(endingAt(`"2026-01-05T12:00:00Z"`))), "0"},
		{"unreadable expiry", "claude", claudeResets(grants(endingAt(`"soon"`))), "0"},
		{"expiry of another type", "claude", claudeResets(grants(endingAt(`17`))), "0"},
		{"paused", "claude", claudeResets(grants(strings.Replace(usableGrant, `"paused":false`, `"paused":true`, 1))), "0"},
		{"not usable now", "claude", claudeResets(grants(strings.Replace(usableGrant, `"usable_now":true`, `"usable_now":false`, 1))), "0"},
		{"not said to be usable", "claude", claudeResets(grants(strings.Replace(usableGrant, `"usable_now":true`, `"usable_now":"true"`, 1))), "0"},
		{"unreadable grants beside a good one", "claude", claudeResets(grants(`null`, `7`, `{}`, usableGrant,
			strings.Replace(usableGrant, `"resets_left":1`, `"resets_left":-1`, 1), strings.Replace(usableGrant, `"resets_left":1`, `"resets_left":"1"`, 1),
			strings.Replace(usableGrant, `"resets_left":1`, `"resets_left":0.5`, 1), strings.Replace(usableGrant, `"resets_left":1`, `"resets_left":1e300`, 1))), "1"},
		{"not eligible", "claude", claudeResets(strings.Replace(grants(usableGrant), `"eligible":true`, `"eligible":false`, 1)), "0"},
		{"no block", "claude", claudeResets(""), unknown},
		{"null block", "claude", claudeResets("null"), unknown},
		{"block of another type", "claude", claudeResets(`[1]`), unknown},
		{"eligible unreadable", "claude", claudeResets(`{"eligible":"yes","grants":[` + usableGrant + `]}`), unknown},
		{"grants missing", "claude", claudeResets(`{"eligible":true}`), unknown},
		{"grants of another type", "claude", claudeResets(`{"eligible":true,"grants":{"a":` + usableGrant + `}}`), unknown},
		{"Codex has two", "codex", codexResets(`{"available_count":2,"applicable_available_count":0}`), "2"},
		{"Codex has none", "codex", codexResets(`{"available_count":0,"applicable_available_count":0}`), "0"},
		{"Codex says nothing", "codex", codexResets(""), unknown},
		{"Codex null", "codex", codexResets("null"), unknown},
		{"Codex count unreadable", "codex", codexResets(`{"available_count":"2"}`), unknown},
		{"Codex count negative", "codex", codexResets(`{"available_count":-1}`), unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(login(tc.provider, "a"))
			w.replies["a"] = tc.answer
			dir := t.TempDir()
			p := w.open(t, dir)
			w.tick(p, 0)
			readings := all(t, p.store, KindReading)
			if len(readings) != 1 || len(readings[0].Windows) != 1 || readings[0].Windows[0].UsedPercent != 50 {
				t.Fatalf("readings = %+v", readings)
			}
			got := unknown
			if count := readings[0].FreeResets; count != nil {
				got = fmt.Sprint(*count)
			}
			if until := readings[0].FreeResetsUntil; !until.IsZero() {
				got += " until " + until.Format(time.RFC3339Nano)
			}
			if got != tc.want {
				t.Errorf("free resets = %s, want %s", got, tc.want)
			}
			if line := readLog(t, dir); strings.Contains(line, `"free_resets"`) != (tc.want != unknown) || strings.Contains(line, "free_resets_until") != strings.Contains(tc.want, "until") {
				t.Errorf("log line = %s", line)
			}
			if known := len(p.freeResets()) == 1; known != (tc.want != unknown && tc.want != "0") {
				t.Errorf("published = %v", p.freeResets())
			}
		})
	}
}

func TestClaudeReadAsksForTheFreeResets(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(usableGrant))
	w.tick(w.open(t, t.TempDir()), 0)
	if got := w.seen[0]; got.Method != http.MethodGet || got.URL.String() != "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1" {
		t.Fatalf("request = %s %s", got.Method, got.URL)
	}
}

// Every poll finds fresh headers, and the endpoint takes two seconds to answer.
func TestFreeResetsOfABusyLoginAreReadEveryHalfHour(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, interval := range []time.Duration{5 * time.Minute, 7 * time.Minute, 45 * time.Minute} {
			t.Run(provider+" "+interval.String(), func(t *testing.T) {
				w := newWorld(login(provider, "a"))
				w.replies["a"] = claudeResets(grants(usableGrant))
				if provider == "codex" {
					w.replies["a"] = codexResets(`{"available_count":1}`)
				}
				p := w.open(t, t.TempDir())
				p.interval = interval
				var reads []time.Time
				do := p.deps.Do
				p.deps.Do = func(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
					w.now = w.now.Add(2 * time.Second)
					reads = append(reads, w.now)
					return do(ctx, auth, req)
				}
				start := w.now
				for poll := range 40 {
					w.now = start.Add(time.Duration(poll) * interval)
					w.auths[0].Quota = claudeHeaders("0.5", "1767873600", w.now.Add(-time.Second))
					if provider == "codex" {
						w.auths[0].Quota = coreauth.QuotaState{ObservedAt: w.now.Add(-time.Second), Signals: map[string]string{
							"X-Codex-Primary-Used-Percent": "50", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1767873600",
						}}
					}
					p.poll(context.Background())
				}
				longest := max(maxUnread, interval)
				for i := 1; i < len(reads); i++ {
					if gap := reads[i].Sub(reads[i-1]); gap > longest {
						t.Fatalf("%s between two reads, want at most %s", gap, longest)
					}
				}
				if most := int(40*interval/(20*time.Minute)) + 1; len(reads) < 2 || (interval < maxUnread && len(reads) > most) {
					t.Fatalf("%d reads in 40 polls", len(reads))
				}
			})
		}
	}
}

func TestOnlyTheLastReadSaysAFreeResetIsLeft(t *testing.T) {
	has := claudeResets(grants(usableGrant))
	for name, tc := range map[string]struct {
		then  reply
		after time.Duration
	}{
		"redeemed":              {claudeResets(grants(redeemedGrant)), 5 * time.Minute},
		"no longer said":        {claudeResets(""), 5 * time.Minute},
		"the read failed":       {reply{status: http.StatusInternalServerError}, 5 * time.Minute},
		"the answer is garbage": {reply{status: http.StatusOK, body: "<html>"}, 5 * time.Minute},
		"no windows in it":      {reply{status: http.StatusOK, body: `{"cedar_ember":` + grants(usableGrant) + `}`}, 5 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(login("claude", "a"), login("claude", "b"))
			w.replies["a"], w.replies["b"] = has, has
			p := w.open(t, t.TempDir())
			w.tick(p, 0)
			if got := slices.Sorted(maps.Keys(p.freeResets())); !slices.Equal(got, []string{"a", "b"}) {
				t.Fatalf("free resets of %v", got)
			}
			w.replies["a"] = tc.then
			w.tick(p, tc.after)
			if got := slices.Sorted(maps.Keys(p.freeResets())); !slices.Equal(got, []string{"b"}) {
				t.Fatalf("free resets of %v, want only b's", got)
			}
			w.replies["a"] = has
			w.tick(p, maxBackoff)
			if len(p.freeResets()) != 2 {
				t.Fatal("a good read did not bring it back")
			}
		})
	}
}

// The login is busy again when its retry is due: fresh headers do not put the read off.
func TestAFailedReadOfABusyLoginIsRetriedOnTime(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(usableGrant))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	w.replies["a"] = reply{status: http.StatusInternalServerError}
	w.tick(p, 5*time.Minute)
	w.replies["a"] = claudeResets(grants(usableGrant))
	w.auths[0].Quota = claudeHeaders("0.5", "1767873600", w.now.Add(5*time.Minute-time.Second))
	w.tick(p, 5*time.Minute)
	if len(p.freeResets()) != 1 {
		t.Fatalf("after %d reads the free reset is still unknown", len(w.seen))
	}
}

func TestFreeResetsAreOfTheAccountThatWasRead(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(usableGrant))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	w.auths[0].Metadata["email"] = "other@example.com" // the same file, signed in again
	if got := p.freeResets(); len(got) != 0 {
		t.Fatalf("another account's free reset is published: %v", got)
	}
}

func TestFreeResetsSurviveARestartAndAFullDisk(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(endingAt(`"2026-01-20T00:00:00Z"`)))
	dir := t.TempDir()
	w.tick(w.open(t, dir), 0)
	p := w.open(t, dir)
	want := coreauth.FreeReset{ReadAt: t0, Until: time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)}
	if got := p.freeResets()["a"]; !got.ReadAt.Equal(want.ReadAt) || !got.Until.Equal(want.Until) {
		t.Fatalf("after a restart: %+v, want %+v", got, want)
	}
	w.tick(p, 5*time.Minute)
	if errClose := p.store.file.Close(); errClose != nil { // the next write fails
		t.Fatal(errClose)
	}
	w.replies["a"] = claudeResets(grants(redeemedGrant))
	w.tick(p, 5*time.Minute)
	if !p.failing || len(p.freeResets()) != 0 {
		t.Fatalf("failing = %v, free resets = %v: a read that was not written was ignored", p.failing, p.freeResets())
	}
}

func TestLogLinesWithoutFreeResetsLoad(t *testing.T) {
	dir := t.TempDir()
	line := `{"seq":1,"at":"2026-01-05T11:55:00Z","kind":"reading","login":"a@example.com","provider":"claude","auth":"a","observed_at":"2026-01-05T11:55:00Z","source":"usage-endpoint","windows":[{"name":"7d","used_percent":20}]}` + "\n"
	if errWrite := os.WriteFile(filepath.Join(dir, "usage-history-0123456789ab-1.jsonl"), []byte(line), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	p := newWorld(login("claude", "a")).open(t, dir)
	if records := all(t, p.store); len(records) != 1 || records[0].FreeResets != nil || len(p.freeResets()) != 0 {
		t.Fatalf("records = %+v, free resets = %v", records, p.freeResets())
	}
}

func TestRecorderPublishesFreeResetsWhileItIsOn(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeResets(grants(usableGrant))
	deps := w.deps()
	var published []map[string]coreauth.FreeReset // under the recorder's lock
	deps.SetFreeResets = func(resets map[string]coreauth.FreeReset) { published = append(published, resets) }
	polled := make(chan struct{})
	polls := 0
	deps.wait = func(ctx context.Context, _ time.Duration) bool {
		if polls++; polls == 1 {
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
	if len(published) != 3 || len(published[0]) != 0 || len(published[1]) != 1 || published[2] != nil {
		t.Fatalf("published %v, want nothing, a's reset, then nil for off", published)
	}
	r.publish(stale, map[string]coreauth.FreeReset{"a": {ReadAt: t0}}) // a poll that ends late
	if len(published) != 3 {
		t.Fatal("a stopped run published")
	}
}
