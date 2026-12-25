package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

const (
	claudeResetsEnv             = "KEY_BUDGET_TEST_CLAUDE_RESETS"
	storeThatStopsEnv           = "KEY_BUDGET_TEST_STORE_THAT_STOPS"
	loopbackBehindTheFakesProxy = "https://127.0.0.1:1"
	otherClaudeLogin            = "b…@example.com"
	nitroForAnHour              = `"id":"nitro-1","op":"mode","key":"agent","mode":"nitro","minutes":60`
)

type redeemRequest struct{ organization, grant, id string }

type fakeResets struct {
	mu            sync.Mutex
	requests      []redeemRequest
	neverAnswers  bool
	refillsLogins func()
}

func (f *fakeResets) redeem(w http.ResponseWriter, r *http.Request, body []byte) {
	f.mu.Lock()
	request := ojson.ParseBytes(body)
	f.requests = append(f.requests, redeemRequest{strings.Split(r.URL.Path, "/")[3], request.Get("grant_id").String(), request.Get("request_id").String()})
	neverAnswers := f.neverAnswers
	f.mu.Unlock()
	if neverAnswers {
		<-r.Context().Done()
		return
	}
	f.refillsLogins()
	_, _ = fmt.Fprint(w, `{"result":"reset"}`)
}

func (f *fakeResets) received() []redeemRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

type nitroGateway struct {
	*enforcedGateway
	enforce string
	perDay  int
}

func startNitroGateway(t *testing.T, enforce string, claudeUsed int64, env ...string) *nitroGateway {
	t.Helper()
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	fake := fakeProvidersBehindAProxy(t)
	fake.resets.refillsLogins = func() {
		fake.claudeUsed.Store(0)
		fake.claudeSays.Store(aLoginServes)
	}
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.env = append([]string{"SSL_CERT_FILE=" + fake.certFile, claudeResetsEnv + "=" + loopbackBehindTheFakesProxy}, env...)
	for organization, email := range map[string]string{"org-a": "anna@example.com", "org-b": "bert@example.com"} {
		files.addLogin(t, "claude", email, fake.proxyURL, false)
		path := filepath.Join(files.dir, "auths", "claude-"+email+".json")
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(strings.Replace(string(content), "{", `{"organization_uuid":"`+organization+`",`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	n := &nitroGateway{enforcedGateway: &enforcedGateway{fake: fake, files: files, upstream: upstream}, enforce: enforce, perDay: 1}
	n.useUp(claudeUsed)
	n.configure(t)
	n.gateway = files.start(t)
	n.untilBothLevelsAre(claudeUsed)
	return n
}

func (n *nitroGateway) useUp(claudeUsed int64) {
	n.fake.claudeUsed.Store(claudeUsed)
	n.fake.claudeSays.Store(aLoginIsUsedUp)
}

func (n *nitroGateway) configure(t *testing.T) {
	t.Helper()
	n.enforcedGateway.configure(t, n.enforce, "limited")
	n.files.edit(t, ", guarantee: {claude: {usd-per-day: 40}}", "")
	n.files.edit(t, "extra-usd-per-day: 100}", fmt.Sprintf("extra-usd-per-day: 100, redemptions-per-day: %d}", n.perDay))
}

func (n *nitroGateway) untilBothLevelsAre(claudeUsed int64) {
	n.t.Helper()
	eventually(n.t, "the file watcher runs", func() bool { return strings.Contains(n.log.String(), "file watcher started") })
	eventually(n.t, "both logins' levels are known", func() bool {
		return n.levelIs("claude", onlyClaudeLogin, fmt.Sprint(claudeUsed))() && n.levelIs("claude", otherClaudeLogin, fmt.Sprint(claudeUsed))()
	}, func() string { return n.status("client-manager").Raw + "\n" + n.log.String() })
	eventually(n.t, "budgets are "+n.enforce, func() bool {
		return n.provider("claude").Get("enforcing").Bool() == (n.enforce == "on")
	}, func() string { return n.provider("claude").Raw })
}

func (n *nitroGateway) restartOnEmptyLogins(how syscall.Signal, claudeUsed int64) {
	n.t.Helper()
	n.checkLog()
	n.end(how)
	n.useUp(claudeUsed)
	n.history++
	n.configure(n.t)
	n.gateway = n.files.start(n.t)
	n.untilBothLevelsAre(claudeUsed)
}

func (n *nitroGateway) isRefused() {
	n.t.Helper()
	if status, body := n.call(http.MethodPost, "/v1/messages", "client-agent", claudeCall, nil); status == http.StatusOK {
		n.t.Errorf("a login without quota served: %s", body)
	}
}

func (n *nitroGateway) isRefusedForAWhile() {
	n.t.Helper()
	const refusals, enoughForALookAndItsRequest = 30, 100 * time.Millisecond
	for range refusals {
		n.isRefused()
		time.Sleep(enoughForALookAndItsRequest)
	}
}

func (n *nitroGateway) hasRedeemed(when string, want int) {
	n.t.Helper()
	if got := n.fake.resets.received(); len(got) != want {
		n.t.Fatalf("%s: %d redeem requests, want %d: %+v\n%s", when, len(got), want, got, n.log)
	}
}

func (n *nitroGateway) untilRedeemed(want int) {
	n.t.Helper()
	eventually(n.t, fmt.Sprintf("%d redeem requests", want), func() bool {
		return len(n.fake.resets.received()) >= want
	}, func() string { return n.status("client-manager").Raw + "\n" + n.log.String() })
}

func (n *nitroGateway) untilARefusalRedeems(want int) {
	n.t.Helper()
	n.isRefused()
	n.untilRedeemed(want)
}

func (n *nitroGateway) countedToday() string {
	return n.status("client-manager").Get("agent_bounds.redemptions_used").Raw
}

func (n *nitroGateway) redemptionsTold() (told []string) {
	_, body := n.call(http.MethodGet, "/v1/budgets/events?limit=500", "client-manager", "", nil)
	for _, event := range ojson.Parse(body).Get(`events.#(kind=="redemption")#`).Array() {
		told = append(told, event.Get("reason").String()+" "+event.Get("detail.attempt").String())
	}
	return told
}

func (n *nitroGateway) untilTold(want ...string) {
	n.t.Helper()
	eventually(n.t, "the redemption is in the feed", func() bool { return slices.Equal(n.redemptionsTold(), want) },
		func() string { return strings.Join(n.redemptionsTold(), "\n") })
}

func TestAManagersNitroChangeRedeemsOneFreeResetADayAlsoOverRestarts(t *testing.T) {
	t.Parallel()
	n := startNitroGateway(t, "on", 95)
	n.isRefusedForAWhile()
	n.hasRedeemed("while the key is limited", 0)

	made := n.mustChange(nitroForAnHour)
	if again := n.mustChange(nitroForAnHour); again.Raw != made.Raw {
		t.Errorf("a repeat answers %s, the first time %s", again.Raw, made.Raw)
	}
	n.untilARefusalRedeems(1)
	eventually(t, "the refilled login serves the retry", func() bool {
		status, _ := n.call(http.MethodPost, "/v1/messages", "client-agent", claudeCall, nil)
		return status == http.StatusOK
	}, n.log.String)
	first := n.fake.resets.received()[0]
	if first.grant != "grant-1" || first.id == "" {
		t.Errorf("redeemed with %+v", first)
	}
	n.untilTold("attempted "+first.id, "worked "+first.id)
	if counted := n.countedToday(); counted != "1" {
		t.Errorf("%s redemptions are counted, want 1", counted)
	}

	for _, how := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		n.restartOnEmptyLogins(how, 100)
		if again := n.mustChange(nitroForAnHour); again.Raw != made.Raw {
			t.Errorf("after %s a repeat answers %s, the first time %s", how, again.Raw, made.Raw)
		}
		n.isRefusedForAWhile()
		n.hasRedeemed("with the day's bound used, after "+how.String(), 1)
		if counted := n.countedToday(); counted != "1" {
			t.Errorf("after %s %s redemptions are counted, want 1", how, counted)
		}
		another := strings.Replace(nitroForAnHour, "nitro-1", "nitro-after-"+how.String(), 1)
		if status, body := n.change("client-manager", another); status != http.StatusUnprocessableEntity || body.Get("error.code").String() != "over_daily_redemptions" {
			t.Errorf("after %s another nitro change: %d %s", how, status, body.Raw)
		}
	}

	n.perDay = 2
	n.restartOnEmptyLogins(syscall.SIGTERM, 100)
	n.untilARefusalRedeems(2)
	second := n.fake.resets.received()[1]
	if second.organization == first.organization || second.id == first.id {
		t.Errorf("redeemed %+v and then %+v, want another login and another id", first, second)
	}
	n.untilTold("attempted "+first.id, "worked "+first.id, "attempted "+second.id, "worked "+second.id)
	n.checkLog()
}

func TestANitroChangeRedeemsNothingAt94Percent(t *testing.T) {
	t.Parallel()
	n := startNitroGateway(t, "on", 94)
	n.mustChange(nitroForAnHour)
	n.isRefusedForAWhile()
	n.hasRedeemed("at 94% by the poll", 0)

	n.restartOnEmptyLogins(syscall.SIGTERM, 95)
	n.fake.claudeUsed.Store(94)
	readsBefore := n.fake.usageReads.Load()
	n.isRefusedForAWhile()
	if n.fake.usageReads.Load() == readsBefore {
		t.Error("the logins weren't read again before a redemption")
	}
	n.hasRedeemed("at 95% by the poll and 94% by the fresh read", 0)

	n.restartOnEmptyLogins(syscall.SIGTERM, 95)
	n.untilARefusalRedeems(1)
	n.checkLog()
}

func TestNothingIsRedeemedWhileClaudeIsNotEnforcing(t *testing.T) {
	t.Parallel()
	for _, enforce := range []string{"off", "when-ready"} {
		t.Run(enforce, func(t *testing.T) {
			t.Parallel()
			n := startNitroGateway(t, enforce, 100)
			n.mustChange(nitroForAnHour)
			readsBefore := n.fake.usageReads.Load()
			n.isRefusedForAWhile()
			n.hasRedeemed("with enforce: "+enforce, 0)
			if reads := n.fake.usageReads.Load() - readsBefore; reads != 0 {
				t.Errorf("%d reads for a redemption that may not happen", reads)
			}

			n.enforce = "on"
			n.configure(t)
			n.untilBothLevelsAre(100)
			n.untilARefusalRedeems(1)
			n.checkLog()
		})
	}
}

type storeThatStopsAfterARedemption struct {
	kvstore.KVClient
	path string
}

func serveFromAStoreThatStops(path string) error {
	store, err := kvstore.OpenBoltStore(path)
	if err != nil {
		return err
	}
	stops := storeThatStopsAfterARedemption{store, path}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return stops, true, nil })
	return nil
}

func (s storeThatStopsAfterARedemption) KVSet(ctx context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	written, err := s.KVClient.KVSet(ctx, key, value, opts)
	if _, errStat := os.Stat(s.path + ".stops"); err == nil && errStat == nil && strings.HasPrefix(key, "kb:v1:redeem:") {
		if err = os.WriteFile(s.path+".stopped", nil, 0o600); err != nil {
			return false, err
		}
		select {}
	}
	return written, err
}

func TestAKillBetweenTheSaveAndTheRedeemCallNeverRedeemsAgain(t *testing.T) {
	t.Parallel()
	stored := filepath.Join(t.TempDir(), "stops.db")
	if err := os.WriteFile(stored+".stops", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := startNitroGateway(t, "on", 100, storeThatStopsEnv+"="+stored)
	n.mustChange(nitroForAnHour)
	n.isRefused()
	eventually(t, "the attempt is saved", func() bool {
		_, err := os.Stat(stored + ".stopped")
		return err == nil
	}, n.log.String)
	n.hasRedeemed("between the save and the call", 0)
	if err := os.Remove(stored + ".stops"); err != nil {
		t.Fatal(err)
	}
	n.perDay = 2
	n.restartOnEmptyLogins(syscall.SIGKILL, 100)
	n.isRefusedForAWhile()
	n.hasRedeemed("after the kill", 0)
	if counted := n.countedToday(); counted != "1" {
		t.Errorf("%s redemptions are counted after the kill, want 1", counted)
	}
	n.checkLog()
}

func TestAKillBeforeTheAnswerNeverRedeemsAgain(t *testing.T) {
	t.Parallel()
	for _, how := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(how.String(), func(t *testing.T) {
			t.Parallel()
			n := startNitroGateway(t, "on", 100)
			n.fake.resets.mu.Lock()
			n.fake.resets.neverAnswers = true
			n.fake.resets.mu.Unlock()
			n.mustChange(nitroForAnHour)
			n.untilARefusalRedeems(1)
			n.perDay = 2
			n.restartOnEmptyLogins(how, 100)
			n.isRefusedForAWhile()
			n.hasRedeemed("after "+how.String(), 1)
			if counted := n.countedToday(); counted != "1" {
				t.Errorf("%s redemptions are counted after %s, want 1", counted, how)
			}
			n.checkLog()
		})
	}
}
