package keybudget

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const tokenMark = "sk-made-up-token-of-"

type loopbackOnly struct {
	t    *testing.T
	next http.RoundTripper
}

func (l loopbackOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if ip := net.ParseIP(req.URL.Hostname()); ip == nil || !ip.IsLoopback() {
		l.t.Errorf("a request left for %s", req.URL.Host)
		return nil, errors.New("not a loopback address")
	}
	return l.next.RoundTrip(req)
}

type fakeLogin struct {
	used, afterReset float64
	resets           time.Time
	grant            string
	grantEnds        time.Time
	usage            string
	organization     string
}

type sentRedeem struct {
	login, path string
	body        []byte
	header      http.Header
}

type fakeClaude struct {
	mu      sync.Mutex
	logins  map[string]*fakeLogin
	reads   []string
	redeems []sentRedeem
	readsAs func(w http.ResponseWriter, login string) bool
	answers func(w http.ResponseWriter, r *http.Request, login *fakeLogin)
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "+tokenMark)
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	login := f.logins[name]
	if login == nil {
		f.mu.Unlock()
		http.Error(w, "who is that", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		f.reads = append(f.reads, name)
		usage, readsAs := login.usage, f.readsAs
		if usage == "" {
			usage = login.usageBody()
		}
		f.mu.Unlock()
		if readsAs == nil || !readsAs(w, name) {
			_, _ = io.WriteString(w, usage)
		}
		return
	}
	f.redeems = append(f.redeems, sentRedeem{login: name, path: r.URL.Path, body: body, header: r.Header.Clone()})
	answers := f.answers
	f.mu.Unlock()
	if answers == nil {
		answers = f.resets
	}
	answers(w, r, login)
}

func (f *fakeClaude) resets(w http.ResponseWriter, _ *http.Request, login *fakeLogin) {
	f.refill(login)
	_, _ = io.WriteString(w, `{"result":"reset"}`)
}

func (f *fakeClaude) refill(login *fakeLogin) {
	f.mu.Lock()
	defer f.mu.Unlock()
	login.used, login.grant = login.afterReset, ""
	login.resets = login.resets.Add(24 * time.Hour)
}

func (l *fakeLogin) usageBody() string {
	if l.grant == "" {
		return fmt.Sprintf(`{"seven_day":{"utilization":%g,"resets_at":%q}}`, l.used, l.resets.Format(time.RFC3339))
	}
	ends := "null"
	if !l.grantEnds.IsZero() {
		ends = fmt.Sprintf("%q", l.grantEnds.Format(time.RFC3339))
	}
	return fmt.Sprintf(`{"seven_day":{"utilization":%g,"resets_at":%q},"cedar_ember":{"eligible":true,"next_grant_id":%q,"grants":[{"id":%q,"resets_left":1,"usable_now":true,"paused":false,"clears":["five_hour","seven_day"],"ends_at":%s}]}}`,
		l.used, l.resets.Format(time.RFC3339), l.grant, l.grant, ends)
}

func answering(status int, body string) func(http.ResponseWriter, *http.Request, *fakeLogin) {
	return func(w http.ResponseWriter, _ *http.Request, _ *fakeLogin) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

type clearedLogin struct {
	authID string
	before time.Time
}

type redeemBench struct {
	t        *testing.T
	fake     *fakeClaude
	client   *http.Client
	url      string
	kv       *flakyClient
	feed     *gateFeed
	logs     *lockedLog
	redeemer *Redeemer
	budgets  *Budgets

	mu        sync.Mutex
	now       time.Time
	disabled  map[string]bool
	modes     map[string]string
	enforcing bool

	withoutStore bool
	refillErr    error
	cleared      []clearedLogin
	published    [][]LoginLevels
	block        *config.KeyBudgetsConfig
}

type lockedLog struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
}

func newRedeemBench(t *testing.T) *redeemBench {
	t.Helper()
	b := &redeemBench{
		t: t, now: testNow, enforcing: true, disabled: map[string]bool{}, modes: map[string]string{}, kv: openStore(t), feed: &gateFeed{}, logs: &lockedLog{},
		fake: &fakeClaude{logins: map[string]*fakeLogin{
			"a": {used: 100, resets: testNow.Add(120 * time.Hour), grant: "grant-a", organization: "org-a"},
			"b": {used: 97, resets: testNow.Add(72 * time.Hour), grant: "grant-b", organization: "org-b"},
		}},
	}
	out, level := log.StandardLogger().Out, log.GetLevel()
	log.SetOutput(b.logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetLevel(level)
	})
	server := httptest.NewServer(b.fake)
	t.Cleanup(server.Close)
	b.client, b.url = &http.Client{Transport: loopbackOnly{t: t, next: http.DefaultTransport.(*http.Transport).Clone()}}, server.URL
	names := filepath.Join(t.TempDir(), "key-names.json")
	writeNames(t, names, map[string]string{})
	block := config.DefaultKeyBudgetsConfig()
	block.NamesFile, block.Timezone, block.Enforce = names, "America/New_York", config.KeyBudgetEnforceOn
	block.Keys = []config.KeyBudgetKey{{Name: "sprint", Mode: config.KeyBudgetModeNitro}, {Name: "second", Mode: config.KeyBudgetModeNitro}}
	b.block = &block
	b.restart()
	t.Cleanup(b.stop)
	b.poll()
	b.published = nil
	return b
}

func (b *redeemBench) clock() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now
}

func (b *redeemBench) at(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.now = now
}

func (b *redeemBench) enforce(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.enforcing = on
}

func (b *redeemBench) setMode(key, mode string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.modes[key] = mode
}

func (b *redeemBench) restart() {
	b.t.Helper()
	enabled := func(authID string) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !b.disabled[authID]
	}
	b.stop()
	b.budgets = newBudgets(Deps{Enabled: enabled}, b.store(), b.clock)
	b.budgets.Join(Neighbours{Feed: b.feed})
	b.budgets.Apply(b.block)
	b.redeemer = NewRedeemer(b.budgets, RedeemDeps{
		BaseURL: b.url,
		Login: func(authID string) (RedeemableLogin, bool) {
			name := strings.TrimPrefix(authID, "auth-")
			b.fake.mu.Lock()
			defer b.fake.mu.Unlock()
			login := b.fake.logins[name]
			if login == nil {
				return RedeemableLogin{}, false
			}
			return RedeemableLogin{Organization: login.organization, Do: func(ctx context.Context, req *http.Request) (*http.Response, error) {
				req = req.WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+tokenMark+name)
				return b.client.Do(req)
			}}, true
		},
		Enforcing: func(provider string, _ time.Time) bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.enforcing && provider == "claude"
		},
		ModeNow: func(key string, _ time.Time) string {
			b.mu.Lock()
			defer b.mu.Unlock()
			return cmp.Or(b.modes[key], config.KeyBudgetModeNitro)
		},
		Refilled: func(_ context.Context, authID string, before time.Time) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.cleared = append(b.cleared, clearedLogin{authID, before})
			return b.refillErr
		},
		Publish: func(levels []LoginLevels) {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.published = append(b.published, levels)
		},
	})
}

func (b *redeemBench) stop() {
	if b.budgets != nil {
		_ = b.redeemer.Finish(context.Background())
		b.budgets.Shutdown(context.Background())
	}
}

func (b *redeemBench) store() *KV {
	if b.withoutStore {
		return storeOn(nil)
	}
	return storeOn(b.kv)
}

func (b *redeemBench) levels(change ...func(*LoginLevels)) []LoginLevels {
	b.fake.mu.Lock()
	defer b.fake.mu.Unlock()
	var levels []LoginLevels
	for name, login := range b.fake.logins {
		levels = append(levels, LoginLevels{
			AuthID: "auth-" + name, Index: "index-" + name, Provider: "claude", Masked: name + "…@example.com", ReadAt: b.clock(),
			Levels:     []Level{{Window: Window7d, Used: login.used, ResetsAt: login.resets}},
			FreeResets: len(login.grant) / max(len(login.grant), 1), FreeResetsKnown: true,
		})
	}
	slices.SortFunc(levels, func(x, y LoginLevels) int { return strings.Compare(x.Index, y.Index) })
	for i := range levels {
		for _, changed := range change {
			changed(&levels[i])
		}
	}
	return levels
}

func (b *redeemBench) poll(change ...func(*LoginLevels)) {
	b.redeemer.SetLevels(b.levels(change...))
	b.redeemer.tasks.Wait()
}

func only(name string, change func(*LoginLevels)) func(*LoginLevels) {
	return func(login *LoginLevels) {
		if login.Index == "index-"+name {
			change(login)
		}
	}
}

var noLoginLeft = &auth.Error{Code: "auth_unavailable", Message: "no auth available"}

func (b *redeemBench) refused() {
	b.refusedAs("sprint", config.KeyBudgetModeNitro, noLoginLeft, "claude")
}

func (b *redeemBench) refusedAs(key, mode string, err error, providers ...string) {
	b.redeemer.Refused(key, mode, providers, err, b.clock())
	b.redeemer.tasks.Wait()
}

func (b *redeemBench) redeemed() []string {
	b.fake.mu.Lock()
	defer b.fake.mu.Unlock()
	logins := []string{}
	for _, sent := range b.fake.redeems {
		logins = append(logins, sent.login)
	}
	return logins
}

func (b *redeemBench) wantRedeemed(when string, logins ...string) {
	b.t.Helper()
	if got := b.redeemed(); !slices.Equal(got, logins) {
		b.t.Fatalf("%s: the endpoint was asked to redeem %v, want %v\n%s", when, got, logins, b.logs)
	}
}

func (b *redeemBench) told() []string {
	b.feed.mu.Lock()
	defer b.feed.mu.Unlock()
	seen, told := map[string]bool{}, []string{}
	for _, event := range b.feed.events {
		if event.Kind == EventRedemption && !seen[event.ID] {
			seen[event.ID] = true
			told = append(told, event.Reason)
		}
	}
	return told
}

func (b *redeemBench) endsTold() int {
	b.feed.mu.Lock()
	defer b.feed.mu.Unlock()
	ends := 0
	for _, event := range b.feed.events {
		if event.Kind == EventRedemption && event.Reason != RedeemedAttempted {
			ends++
		}
	}
	return ends
}

func (b *redeemBench) failWrites(err error) {
	b.kv.mu.Lock()
	defer b.kv.mu.Unlock()
	b.kv.setErr = err
}

func (b *redeemBench) wantTold(when string, reasons ...string) {
	b.t.Helper()
	if got := b.told(); !slices.Equal(got, reasons) {
		b.t.Errorf("%s: the feed says %v, want %v", when, got, reasons)
	}
}

func (b *redeemBench) clearedLogins() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	logins := []string{}
	for _, cleared := range b.cleared {
		logins = append(logins, cleared.authID)
	}
	return logins
}

func bodyField(sent sentRedeem, name string) string { return ojson.GetBytes(sent.body, name).String() }
