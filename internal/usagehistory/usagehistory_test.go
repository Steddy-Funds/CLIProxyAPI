package usagehistory

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var t0 = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

const testCap = 1 << 20

type reply struct {
	status int
	body   string
	header http.Header
	err    error
}

// world is a fake clock, a set of logins and an upstream that answers per login.
type world struct {
	mu      sync.Mutex
	now     time.Time
	auths   []*coreauth.Auth
	replies map[string]reply // by auth index
	calls   map[string]int
	seen    []*http.Request
}

func newWorld(auths ...*coreauth.Auth) *world {
	return &world{now: t0, auths: auths, replies: map[string]reply{}, calls: map[string]int{}}
}

func (w *world) deps() Deps {
	return Deps{
		Auths: func() []*coreauth.Auth {
			out := make([]*coreauth.Auth, len(w.auths))
			for i := range w.auths {
				out[i] = w.auths[i].Clone()
			}
			return out
		},
		Do: func(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.calls[auth.Index]++
			w.seen = append(w.seen, req)
			answer := w.replies[auth.Index]
			if answer.err != nil {
				return nil, answer.err
			}
			header := answer.header
			if header == nil {
				header = http.Header{}
			}
			return &http.Response{StatusCode: answer.status, Header: header, Body: io.NopCloser(strings.NewReader(answer.body))}, nil
		},
		AntigravityBaseURL: func(*coreauth.Auth) string { return "https://antigravity.example" },
		now:                func() time.Time { return w.now },
	}
}

func login(provider, index string) *coreauth.Auth {
	return &coreauth.Auth{
		ID: index, Index: index, Provider: provider, Status: coreauth.StatusActive,
		Metadata: map[string]any{
			"type": provider, "email": index + "@example.com", "access_token": "secret-access-token",
			"refresh_token": "secret-refresh-token", "project_id": "test-project", "account_id": "test-account",
		},
	}
}

func claudeAnswer(used string, resetsAt time.Time) reply {
	return reply{status: http.StatusOK, body: `{"five_hour":null,"seven_day":{"utilization":` + used + `,"resets_at":"` + resetsAt.Format(time.RFC3339Nano) + `"}}`}
}

func claudeHeaders(used, reset string, observedAt time.Time) coreauth.QuotaState {
	return coreauth.QuotaState{ObservedAt: observedAt, Signals: map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": used, "Anthropic-Ratelimit-Unified-7d-Reset": reset,
	}}
}

func (w *world) open(t *testing.T, dir string) *poller {
	t.Helper()
	p := &poller{deps: w.deps(), interval: 5 * time.Minute, logins: map[string]*loginState{}}
	opened, errOpen := openStore(dir, testCap, p.replay)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	p.store = opened
	t.Cleanup(func() {
		if errClose := opened.close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return p
}

func (w *world) tick(p *poller, d time.Duration) {
	w.now = w.now.Add(d)
	p.poll(context.Background())
}

func all(t *testing.T, s *store, kinds ...string) []Record {
	t.Helper()
	page, errQuery := s.query(Query{Kinds: kinds, Limit: MaxQueryRecords})
	if errQuery != nil {
		t.Fatal(errQuery)
	}
	return page.Records
}

func summary(records []Record) string {
	var out []string
	for _, rec := range records {
		switch rec.Kind {
		case KindReset:
			out = append(out, rec.Reset+" "+rec.Window)
		case KindLimit:
			out = append(out, "limit "+rec.Window)
		}
	}
	return strings.Join(out, ", ")
}

func TestPollReadsEveryProviderAndKeepsNoSecret(t *testing.T) {
	disabled, keyed := login("claude", "off"), login("claude", "keyed")
	disabled.Disabled = true
	keyed.Metadata, keyed.Attributes = nil, map[string]string{"api_key": "secret-api-key"}
	w := newWorld(login("claude", "a"), login("codex", "b"), login("antigravity", "c"), login("cursor", "d"), disabled, keyed)
	reset := t0.Add(50 * time.Hour)
	w.replies["a"] = reply{status: 200, body: `{"five_hour":{"utilization":7,"resets_at":null},"seven_day":{"utilization":26.5,"resets_at":"` +
		reset.Add(-60*time.Millisecond).Format(time.RFC3339Nano) + `"},"seven_day_opus":null,"extra_usage":{"utilization":3},
		"limits":[{"kind":"weekly_scoped","percent":12,"resets_at":null,"scope":{"model":{"display_name":"Fable"}}}]}`}
	w.replies["b"] = reply{status: 200, body: `{"rate_limit":{"limit_reached":false,"primary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_at":` +
		"1767900000" + `,"reset_after_seconds":100},"secondary_window":null}}`}
	w.replies["c"] = reply{status: 200, body: `{"groups":[{"buckets":[
		{"bucketId":"gemini-5h","window":"5h","remainingFraction":1,"resetTime":"` + t0.Add(5*time.Hour+5*time.Minute).Format(time.RFC3339) + `"},
		{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.25,"resetTime":"` + reset.Format(time.RFC3339) + `"},
		{"bucketId":"3p-weekly","window":"weekly","resetTime":"` + reset.Format(time.RFC3339) + `"},
		{"bucketId":"3p-5h","window":"5h"},{"bucketId":"old","disabled":true,"remainingFraction":1}]}]}`}
	dir := t.TempDir()
	p := w.open(t, dir)
	w.tick(p, 5*time.Minute)

	got := map[string]string{}
	for _, rec := range all(t, p.store, KindReading) {
		var windows []string
		for _, window := range rec.Windows {
			text := window.Name + "=" + strings.TrimSuffix(strings.TrimSuffix(time.Duration(window.UsedPercent*float64(time.Second)).String(), "s"), "m0")
			if !window.ResetsAt.IsZero() {
				text += "@" + window.ResetsAt.Format("0215")
			}
			windows = append(windows, text)
		}
		got[rec.Provider+" "+rec.Login+" "+rec.Source] = strings.Join(windows, " ")
	}
	want := map[string]string{
		"claude a@example.com usage-endpoint":      "5h=7 7d=26.5@0714 7d:fable=12",
		"codex b@example.com usage-endpoint":       "7d=40@0819",
		"antigravity c@example.com usage-endpoint": "5h:gemini=0 7d:3p=1m40@0714 7d:gemini=1m15@0714",
	}
	if len(got) != len(want) {
		t.Fatalf("readings = %v", got)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	for _, req := range w.seen {
		if req.Header.Get("Accept") != "application/json" || (req.URL.Host != "antigravity.example" && req.Method != http.MethodGet) {
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
	}
	if data := readLog(t, dir); strings.Contains(data, "secret") {
		t.Fatal("the log holds a credential")
	}
}

func readLog(t *testing.T, dir string) string {
	t.Helper()
	paths, errGlob := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if errGlob != nil {
		t.Fatal(errGlob)
	}
	var out strings.Builder
	for _, path := range paths {
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatal(errRead)
		}
		out.Write(data)
	}
	return out.String()
}

func TestFreshHeadersSpareTheEndpoint(t *testing.T) {
	w := newWorld(login("claude", "a"))
	reset := t0.Add(24 * time.Hour)
	w.replies["a"] = claudeAnswer("20", reset)
	p := w.open(t, t.TempDir())
	w.tick(p, 5*time.Minute)
	unix := "1767700800" // t0 + 24h
	w.auths[0].Quota = claudeHeaders("0.21", unix, w.now.Add(2*time.Minute))
	w.tick(p, 5*time.Minute)
	if w.calls["a"] != 1 {
		t.Fatalf("calls = %d, want the endpoint left alone", w.calls["a"])
	}
	// The same headers are no news on the next poll.
	w.tick(p, 5*time.Minute)
	if w.calls["a"] != 2 {
		t.Fatalf("calls = %d, want an active read once headers are old", w.calls["a"])
	}
	readings := all(t, p.store, KindReading)
	if len(readings) != 3 || readings[1].Source != SourceHeaders || readings[1].Windows[0].UsedPercent != 21 || !readings[1].ObservedAt.Equal(t0.Add(7*time.Minute)) {
		t.Fatalf("readings = %+v", readings)
	}
}

func TestFailureBacksOffAloneAndIsAGap(t *testing.T) {
	w := newWorld(login("claude", "bad"), login("claude", "good"))
	w.replies["bad"] = reply{err: errors.New("proxy user:secret@host refused")}
	w.replies["good"] = claudeAnswer("10", t0.Add(24*time.Hour))
	dir := t.TempDir()
	p := w.open(t, dir)
	for range 24 { // two hours
		w.tick(p, 5*time.Minute)
	}
	if w.calls["good"] != 24 {
		t.Errorf("good login read %d times, want 24", w.calls["good"])
	}
	// Tries at 5, 10, 20, 40 and 80 minutes, then hourly.
	if w.calls["bad"] != 5 {
		t.Errorf("bad login read %d times, want 5", w.calls["bad"])
	}
	for _, rec := range all(t, p.store) {
		if rec.Auth == "bad" && (rec.Kind != KindGap || rec.Reason != reasonNetwork || len(rec.Windows) != 0) {
			t.Fatalf("failed read recorded as %+v", rec)
		}
	}
	if strings.Contains(readLog(t, dir), "secret") {
		t.Fatal("the gap holds the error text")
	}
	// The wait survives a restart; a success ends it.
	restarted := w.open(t, dir)
	w.tick(restarted, 5*time.Minute)
	if w.calls["bad"] != 5 {
		t.Fatal("a restart dropped the back-off")
	}
	w.replies["bad"] = claudeAnswer("10", t0.Add(24*time.Hour))
	w.tick(restarted, time.Hour)
	w.tick(restarted, 5*time.Minute)
	if w.calls["bad"] != 7 {
		t.Fatalf("bad login read %d times after it recovered, want 7", w.calls["bad"])
	}
}

func TestRetryAfterAndStatusReasons(t *testing.T) {
	for name, tc := range map[string]struct {
		answer reply
		reason string
		wait   time.Duration
	}{
		"429":        {reply{status: 429, header: http.Header{"Retry-After": {"1800"}}}, "http_429", 30 * time.Minute},
		"long 429":   {reply{status: 429, header: http.Header{"Retry-After": {"999999"}}}, "http_429", maxRetryAfter},
		"401":        {reply{status: 401}, "http_401", 5 * time.Minute},
		"not JSON":   {reply{status: 200, body: "<html>"}, reasonUnreadable, 5 * time.Minute},
		"no windows": {reply{status: 200, body: `{"seven_day":{"utilization":null}}`}, reasonNoWindows, 5 * time.Minute},
		"too large":  {reply{status: 200, body: strings.Repeat(" ", maxAnswerBytes+1)}, reasonUnreadable, 5 * time.Minute},
		"deadline":   {reply{err: context.DeadlineExceeded}, reasonTimeout, 5 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(login("claude", "a"))
			w.replies["a"] = tc.answer
			p := w.open(t, t.TempDir())
			w.tick(p, 0)
			gaps := all(t, p.store)
			if len(gaps) != 1 || gaps[0].Reason != tc.reason || gaps[0].RetryAt.Sub(t0) != tc.wait {
				t.Fatalf("gaps = %+v", gaps)
			}
		})
	}
}

func TestPanicInOneReadIsAGap(t *testing.T) {
	w := newWorld(login("claude", "a"))
	p := w.open(t, t.TempDir())
	p.deps.Do = func(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) { panic("boom") }
	w.tick(p, 0)
	if gaps := all(t, p.store, KindGap); len(gaps) != 1 || gaps[0].Reason != reasonPanic {
		t.Fatalf("gaps = %+v", gaps)
	}
}

func TestEvents(t *testing.T) {
	week := 7 * 24 * time.Hour
	due := t0.Add(time.Hour)
	type step struct {
		after time.Duration
		used  string
		reset time.Time
	}
	for name, tc := range map[string]struct {
		steps []step
		want  string
	}{
		"scheduled":                      {[]step{{0, "80", due}, {2 * time.Hour, "1", due.Add(week)}, {time.Hour, "2", due.Add(week)}}, "scheduled 7d"},
		"scheduled, already used higher": {[]step{{0, "10", due}, {9 * time.Hour, "30", due.Add(week)}}, "scheduled 7d"},
		"scheduled, new time comes late": {[]step{{0, "80", due}, {2 * time.Hour, "0", due}, {time.Hour, "1", due.Add(week)}}, "scheduled 7d"},
		"early, same reset time":         {[]step{{0, "100", due}, {5 * time.Minute, "1", due}, {5 * time.Minute, "2", due}}, "limit 7d, early 7d"},
		"early, new reset time":          {[]step{{0, "50", due}, {5 * time.Minute, "0", due.Add(week)}}, "early 7d"},
		"early, already used higher":     {[]step{{0, "10", due}, {5 * time.Minute, "12", due.Add(4 * 24 * time.Hour)}, {5 * time.Minute, "12", due.Add(4 * 24 * time.Hour)}}, "early 7d"},
		"early, hardly used before":      {[]step{{0, "2", due}, {5 * time.Minute, "0", due.Add(week)}}, "early 7d"},
		"unused window begins on use":    {[]step{{0, "0", due}, {30 * time.Minute, "5", due.Add(30 * time.Minute)}}, ""},
		"limit once, and again":          {[]step{{0, "99", due}, {time.Minute, "100", due}, {time.Minute, "99", due}, {time.Minute, "100", due}, {2 * time.Hour, "100", due.Add(week)}}, "limit 7d, scheduled 7d, limit 7d"},
		"recount and jitter":             {[]step{{0, "50", due}, {time.Minute, "49", due.Add(time.Second)}, {time.Minute, "51", due.Add(-time.Second)}}, ""},
		"unused window rolls on":         {[]step{{0, "0", due}, {30 * time.Minute, "0", due.Add(30 * time.Minute)}}, ""},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(login("claude", "a"))
				dir := t.TempDir()
				p := w.open(t, dir)
				for _, s := range tc.steps {
					w.replies["a"] = claudeAnswer(s.used, s.reset)
					w.tick(p, s.after)
					if restart {
						p = w.open(t, dir)
					}
				}
				if got := summary(all(t, p.store)); got != tc.want {
					t.Fatalf("restart=%v: events = %q, want %q", restart, got, tc.want)
				}
			})
		}
	}
}

func TestStaleHeadersMakeNoEvent(t *testing.T) {
	w := newWorld(login("claude", "a"))
	due := t0.Add(72 * time.Hour)
	unix := "1767873600" // due
	w.replies["a"] = claudeAnswer("100", due)
	dir := t.TempDir()
	p := w.open(t, dir)
	w.tick(p, 0)
	w.replies["a"] = claudeAnswer("1", due) // reset by hand: same reset time
	w.tick(p, 5*time.Minute)
	want := "limit 7d, early 7d"

	// Observed before the reset was seen, read after it.
	w.auths[0].Quota = claudeHeaders("1.0", unix, w.now.Add(-time.Minute))
	w.tick(p, 5*time.Minute)
	// Received after it but still showing the old window, at its limit or below: the
	// endpoint settles it, also after a restart.
	for _, used := range []string{"1.0", "0.80", "0.80"} {
		w.auths[0].Quota = claudeHeaders(used, unix, w.now.Add(time.Minute))
		w.tick(p, 5*time.Minute)
		if level := p.logins["claude/a"].windows["7d"].used; level != 1 {
			t.Fatalf("a late %s header set the level to %v", used, level)
		}
		p = w.open(t, dir)
	}
	if got := summary(all(t, p.store)); got != want {
		t.Fatalf("events = %q, want %q", got, want)
	}
	// With the endpoint down the headers are kept, marked, and still no event.
	w.replies["a"] = reply{status: 500}
	w.auths[0].Quota = claudeHeaders("1.0", unix, w.now.Add(time.Minute))
	w.tick(p, 5*time.Minute)
	records := all(t, p.store)
	marked := records[len(records)-2]
	if !marked.Unconfirmed || marked.Kind != KindReading || summary(records) != want {
		t.Fatalf("records = %+v", records[len(records)-2:])
	}
	// A real limit hit comes through once the endpoint answers again.
	w.replies["a"] = claudeAnswer("100", due)
	w.tick(p, 10*time.Minute)
	if got := summary(all(t, p.store)); got != want+", limit 7d" {
		t.Fatalf("events = %q", got)
	}
}

func TestHeadersAreTrustedAgainHoursAfterAReset(t *testing.T) {
	w := newWorld(login("claude", "a"))
	due := t0.Add(72 * time.Hour)
	p := w.open(t, t.TempDir())
	w.replies["a"] = claudeAnswer("50", due)
	w.tick(p, 0)
	w.replies["a"] = claudeAnswer("1", due)
	w.tick(p, 5*time.Minute)
	w.tick(p, resetSettle)
	calls := w.calls["a"]
	w.auths[0].Quota = claudeHeaders("0.09", "1767873600", w.now.Add(time.Minute))
	w.tick(p, 5*time.Minute)
	readings := all(t, p.store, KindReading)
	if last := readings[len(readings)-1]; w.calls["a"] != calls || last.Unconfirmed || last.Windows[0].UsedPercent != 9 {
		t.Fatalf("%d more calls, last reading %+v", w.calls["a"]-calls, last)
	}
}

// fableAnswer is a week and a Fable week, both due at due.
func fableAnswer(week, fable string, due time.Time) reply {
	at := due.Format(time.RFC3339)
	return reply{status: http.StatusOK, body: `{"seven_day":{"utilization":` + week + `,"resets_at":"` + at + `"},
		"limits":[{"kind":"weekly_scoped","percent":` + fable + `,"resets_at":"` + at + `","scope":{"model":{"display_name":"Fable"}}}]}`}
}

func TestEveryWindowOfABusyLoginIsRead(t *testing.T) {
	w := newWorld(login("claude", "a"))
	due := t0.Add(72 * time.Hour)
	w.replies["a"] = fableAnswer("20", "60", due)
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	w.replies["a"] = fableAnswer("20", "100", due)
	for range 24 { // two hours of requests to another model, whose headers leave Fable out
		w.auths[0].Quota = claudeHeaders("0.20", "1767873600", w.now.Add(4*time.Minute))
		w.tick(p, 5*time.Minute)
	}
	if w.calls["a"] != 5 {
		t.Errorf("%d endpoint reads in two hours, want the first and one every half hour", w.calls["a"])
	}
	if got := summary(all(t, p.store)); got != "limit 7d:fable" {
		t.Errorf("events = %q", got)
	}
	// A window the endpoint stopped reporting is not asked for again.
	w.replies["a"] = claudeAnswer("20", due)
	calls := w.calls["a"]
	for range 24 {
		w.auths[0].Quota = claudeHeaders("0.20", "1767873600", w.now.Add(4*time.Minute))
		w.tick(p, 5*time.Minute)
	}
	if w.calls["a"] != calls+1 {
		t.Errorf("%d more reads for a window that is gone", w.calls["a"]-calls)
	}
}

func TestFailedReadOfAnUnreadWindowKeepsTheHeaders(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = reply{status: 500}
	w.auths[0].Quota = claudeHeaders("0.20", "1767873600", t0.Add(-time.Minute))
	p := w.open(t, t.TempDir())
	w.tick(p, 0) // never read at the endpoint, so what windows it has is not known
	records := all(t, p.store)
	if len(records) != 2 || records[0].Kind != KindReading || records[0].Unconfirmed || records[1].Kind != KindGap {
		t.Fatalf("records = %+v", records)
	}
}

func TestClaudeHeadersNameTheFableWeek(t *testing.T) {
	quota := claudeHeaders("0.20", "1767873600", t0)
	quota.Signals["Anthropic-Ratelimit-Unified-7d_oi-Utilization"] = "0.61"
	quota.Signals["Anthropic-Ratelimit-Unified-7d_oi-Reset"] = "1767873600"
	quota.Signals["Anthropic-Ratelimit-Unified-7d_oi-Status"] = "rejected"
	windows := windowsFromSignals("claude", quota)
	if len(windows) != 2 || windows[1].Name != "7d:fable" || windows[1].UsedPercent != 61 || !windows[1].Limited {
		t.Fatalf("windows = %+v", windows)
	}
}

func TestALimitHitOnlyHeadersShow(t *testing.T) {
	due := t0.Add(72 * time.Hour)
	const unix, otherWindow = "1767873600", "1767700800"
	for name, tc := range map[string]struct {
		reset        string
		before, then reply
		early        bool // an early reset comes before the headers
		want         string
	}{
		"the endpoint is a point behind": {unix, claudeAnswer("98", due), claudeAnswer("99", due), false, "limit 7d"},
		"the endpoint sees it too":       {unix, claudeAnswer("98", due), claudeAnswer("100", due), false, "limit 7d"},
		"a reset followed at once":       {unix, claudeAnswer("98", due), claudeAnswer("1", due), false, "limit 7d, early 7d"},
		"the endpoint is down":           {unix, claudeAnswer("98", due), reply{status: 500}, false, "limit 7d"},
		"of another window":              {otherWindow, claudeAnswer("98", due), claudeAnswer("99", due), false, ""},
		"late, from before a reset":      {unix, claudeAnswer("98", due), claudeAnswer("1", due), true, "early 7d"},
		"real, soon after a reset":       {unix, claudeAnswer("98", due), claudeAnswer("99", due), true, "early 7d, limit 7d"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(login("claude", "a"))
			p := w.open(t, t.TempDir())
			w.replies["a"] = tc.before
			w.tick(p, 0)
			if tc.early {
				w.replies["a"] = claudeAnswer("1", due)
				w.tick(p, 5*time.Minute)
			}
			w.replies["a"] = tc.then
			w.auths[0].Quota = claudeHeaders("0.99", tc.reset, w.now.Add(4*time.Minute))
			w.auths[0].Quota.Signals["Anthropic-Ratelimit-Unified-7d-Status"] = "rejected"
			w.tick(p, 5*time.Minute)
			w.tick(p, 5*time.Minute)
			if got := summary(all(t, p.store)); got != tc.want {
				t.Errorf("events = %q, want %q", got, tc.want)
			}
			kept := 0
			for _, rec := range all(t, p.store, KindReading) {
				if rec.Unconfirmed && rec.Windows[0].Limited {
					kept++
				}
			}
			if kept != 1 {
				t.Errorf("the headers are kept %d times", kept)
			}
		})
	}
}

func TestCodexHeadersNameWindowsByLength(t *testing.T) {
	windows := windowsFromSignals("codex", coreauth.QuotaState{ObservedAt: t0, Signals: map[string]string{
		"X-Codex-Primary-Used-Percent": "100", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1768000000",
		"X-Codex-Secondary-Used-Percent": "0", "X-Codex-Secondary-Window-Minutes": "0", "X-Codex-Limit-Reached": "true",
	}})
	if len(windows) != 1 || windows[0].Name != "7d" || !windows[0].full() || windows[0].ResetsAt.Unix() != 1768000000 {
		t.Fatalf("windows = %+v", windows)
	}
}

func TestStoreNeverPassesTheCapAndDropsTheOldest(t *testing.T) {
	dir := t.TempDir()
	const limit, writes = 8 << 10, 250
	s, errOpen := openStore(dir, limit, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	for i := range writes {
		if errAppend := s.append([]Record{{At: t0.Add(time.Duration(i) * time.Minute), Kind: KindReading, Login: "a@example.com", Provider: "claude", Auth: "a"}}); errAppend != nil {
			t.Fatal(errAppend)
		}
		if size := len(readLog(t, dir)); size > limit || int64(size) != s.total {
			t.Fatalf("write %d: %d bytes on disk, %d counted, cap %d", i, size, s.total, limit)
		}
	}
	page, errQuery := s.query(Query{Limit: MaxQueryRecords})
	if errQuery != nil {
		t.Fatal(errQuery)
	}
	last := page.Records[len(page.Records)-1].Seq
	if last != writes || page.Records[0].Seq < 2 || uint64(len(page.Records)) != last-page.Records[0].Seq+1 {
		t.Fatalf("kept %d records, %d to %d", len(page.Records), page.Records[0].Seq, last)
	}
	if errClose := s.close(); errClose != nil {
		t.Fatal(errClose)
	}
	// A lower cap applies at once, and the numbering goes on even from nothing.
	s, errOpen = openStore(dir, 1024, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	if size := len(readLog(t, dir)); size > 1024 || s.lastSeq != writes {
		t.Fatalf("after lowering the cap: %d bytes, last %d", size, s.lastSeq)
	}
	if errClose := s.close(); errClose != nil {
		t.Fatal(errClose)
	}
}

func TestStoreRepairsAnUnfinishedWrite(t *testing.T) {
	dir := t.TempDir()
	s, errOpen := openStore(dir, testCap, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	reading := Record{At: t0, Kind: KindReading, Login: "a", Provider: "claude", Auth: "a"}
	limit := reading
	limit.Kind = KindLimit
	if errAppend := s.append([]Record{limit, reading}); errAppend != nil {
		t.Fatal(errAppend)
	}
	path, whole := s.segments[0].path, readLog(t, dir)
	if errClose := s.close(); errClose != nil {
		t.Fatal(errClose)
	}
	line := strings.SplitAfter(whole, "\n")[0]
	for name, tail := range map[string]string{
		"torn line":             line[:len(line)/2],
		"event without reading": strings.Replace(line, `"seq":1`, `"seq":3`, 1),
		"event and torn line":   strings.Replace(line, `"seq":1`, `"seq":3`, 1) + `{"seq":4,`,
	} {
		if errWrite := os.WriteFile(path, []byte(whole+tail), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		s, errOpen = openStore(dir, testCap, nil)
		if errOpen != nil {
			t.Fatal(errOpen)
		}
		if got := readLog(t, dir); got != whole || s.lastSeq != 2 || s.total != int64(len(whole)) {
			t.Errorf("%s: log is %q, last %d", name, got, s.lastSeq)
		}
		if errClose := s.close(); errClose != nil {
			t.Fatal(errClose)
		}
	}
}

func TestQueryPagesFiltersAndBounds(t *testing.T) {
	s, errOpen := openStore(t.TempDir(), testCap, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() {
		if errClose := s.close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	for i := range 50 {
		rec := Record{At: t0.Add(time.Duration(i) * time.Hour), Kind: KindReading, Login: "a@example.com", Provider: "claude", Auth: "a"}
		if i%2 == 1 {
			rec.Login, rec.Auth, rec.Kind = "b@example.com", "b", KindGap
		}
		if errAppend := s.append([]Record{rec}); errAppend != nil {
			t.Fatal(errAppend)
		}
	}
	for name, tc := range map[string]struct {
		query           Query
		count           int
		first, next     uint64
		truncated, none bool
	}{
		"all":           {Query{}, 50, 1, 50, false, false},
		"page":          {Query{Limit: 7}, 7, 1, 7, true, false},
		"next page":     {Query{After: 7, Limit: 7}, 7, 8, 14, true, false},
		"last page":     {Query{After: 45, Limit: 7}, 5, 46, 50, false, false},
		"since":         {Query{Since: t0.Add(40 * time.Hour)}, 10, 41, 50, false, false},
		"until":         {Query{Until: t0.Add(3 * time.Hour)}, 3, 1, 50, false, false},
		"login":         {Query{Login: "B@example.com"}, 25, 2, 50, false, false},
		"auth index":    {Query{Login: "b"}, 25, 2, 50, false, false},
		"kind":          {Query{Kinds: []string{KindGap}, Since: t0.Add(47 * time.Hour)}, 2, 48, 50, false, false},
		"past the end":  {Query{After: 99}, 0, 0, 99, false, true},
		"unknown login": {Query{Login: "c"}, 0, 0, 50, false, true},
	} {
		page, errQuery := s.query(tc.query)
		if errQuery != nil {
			t.Fatal(errQuery)
		}
		if len(page.Records) != tc.count || page.Next != tc.next || page.Truncated != tc.truncated || page.LastSeq != 50 ||
			(!tc.none && page.Records[0].Seq != tc.first) {
			t.Errorf("%s: %d records, next %d, truncated %v", name, len(page.Records), page.Next, page.Truncated)
		}
	}
}

func TestStoreSurvivesFailedWrites(t *testing.T) {
	dir := t.TempDir()
	s, errOpen := openStore(dir, testCap, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	reading := []Record{{At: t0, Kind: KindReading, Login: "a", Provider: "claude", Auth: "a"}}
	if errAppend := s.append(reading); errAppend != nil {
		t.Fatal(errAppend)
	}
	if errClose := s.file.Close(); errClose != nil { // every write now fails
		t.Fatal(errClose)
	}
	if errAppend := s.append(reading); errAppend == nil {
		t.Fatal("a write to a closed file succeeded")
	}
	if errAppend := s.append(reading); errAppend != nil {
		t.Fatalf("the log did not recover: %v", errAppend)
	}
	if records := all(t, s); len(records) != 2 || records[1].Seq != 2 || len(s.segments) != 2 {
		t.Fatalf("records = %+v in %d segments", records, len(s.segments))
	}
	if errClose := s.close(); errClose != nil {
		t.Fatal(errClose)
	}
}

func TestRecorderReloadKeepsLogAndRhythm(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeAnswer("10", t0.Add(24*time.Hour))
	deps := w.deps()
	waits := make(chan time.Duration)
	release := make(chan struct{})
	deps.wait = func(ctx context.Context, d time.Duration) bool {
		select {
		case waits <- d:
		case <-ctx.Done():
			return false
		}
		select {
		case <-release:
			w.now = w.now.Add(d)
			return true
		case <-ctx.Done():
			return false
		}
	}
	r := NewRecorder(deps)
	if _, errQuery := r.Query(Query{}); !errors.Is(errQuery, ErrNotReady) {
		t.Fatalf("query while off: %v", errQuery)
	}
	settings := Settings{Dir: t.TempDir(), MaxBytes: testCap, Interval: 5 * time.Minute}
	r.Apply(&settings)
	if got := <-waits; got != startDelay {
		t.Fatalf("first wait = %s", got)
	}
	release <- struct{}{}
	if got := <-waits; got != 5*time.Minute {
		t.Fatalf("second wait = %s", got)
	}
	r.Apply(&settings) // unchanged: the run goes on
	larger := settings
	larger.MaxBytes *= 2
	r.Apply(&larger)
	if got := <-waits; got != 5*time.Minute {
		t.Fatalf("wait after a reload = %s, want the rest of the interval", got)
	}
	page, errQuery := r.Query(Query{})
	if errQuery != nil || len(page.Records) != 1 || page.MaxBytes != larger.MaxBytes {
		t.Fatalf("page = %+v, %v", page, errQuery)
	}
	if errShutdown := r.Shutdown(context.Background()); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if r.Settings() != nil {
		t.Fatal("still on after shutdown")
	}
}
