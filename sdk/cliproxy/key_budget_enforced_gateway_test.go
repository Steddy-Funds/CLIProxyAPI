package cliproxy

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	onlyClaudeLogin    = "a…@example.com"
	enforcedUSDPerCall = 24
)

type enforcedGateway struct {
	*gateway
	fake     *fakeProviders
	files    gatewayFiles
	upstream string
	history  int
}

func startEnforcedGateway(t *testing.T, enforce, agentMode string, claudeUsed int64) *enforcedGateway {
	t.Helper()
	return startEnforcedGatewayOn(t, enforce, agentMode, claudeUsed, func(string) {})
}

func startEnforcedGatewayOn(t *testing.T, enforce, agentMode string, claudeUsed int64, prepareStore func(path string)) *enforcedGateway {
	t.Helper()
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	fake := fakeProvidersBehindAProxy(t)
	fake.noFreeReset.Store(true)
	fake.claudeUsed.Store(claudeUsed)
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	e := &enforcedGateway{fake: fake, files: files, upstream: upstream}
	e.configure(t, enforce, agentMode)
	prepareStore(filepath.Join(files.dir, "kv.db"))
	e.gateway = files.start(t)
	e.untilItWatchesAndKnows(claudeUsed)
	return e
}

func (e *enforcedGateway) untilItWatchesAndKnows(claudeUsed int64) {
	e.t.Helper()
	eventually(e.t, "the file watcher runs", func() bool { return strings.Contains(e.log.String(), "file watcher started") })
	e.untilLevelIs(claudeUsed)
}

func (e *enforcedGateway) configure(t *testing.T, enforce, agentMode string) {
	t.Helper()
	const usdPerMillion = enforcedUSDPerCall * 1000
	draft := e.files
	draft.config += ".draft"
	draft.write(t, e.upstream, fmt.Sprintf(`key-budgets:
  enforce: %q
  names-file: %s
  prices:
    claude-opus-5-5: {input: %d, output: 0, cache-read: 0}
  keys:
    - {name: product, mode: free, guarantee: {claude: {usd-per-day: 40}}}
    - {name: agent, mode: %s}
    - {name: long, mode: spare}
    - {name: manager, mode: control}
  agent-limits: {max-hours: 2, extra-usd-per-day: 100}
observability:
  usage:
    history: {enabled: true, dir: %s}
`, enforce, e.files.names, usdPerMillion, agentMode, filepath.Join(e.files.dir, fmt.Sprint("history-", e.history))))
	draft.edit(t, `  claude:
    - name: claude-made-up
      base-url: `+e.upstream+`
      keys:
        - {api-key: upstream-limited, priority: 2}
        - {api-key: upstream-good, priority: 1}
`, "")
	whole, err := os.ReadFile(draft.config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(e.files.config, whole, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *enforcedGateway) pollAgainIntoAnotherHistory(t *testing.T, enforce, agentMode string) {
	t.Helper()
	e.history++
	e.configure(t, enforce, agentMode)
}

func (e *enforcedGateway) untilLevelIs(claudeUsed int64) {
	e.t.Helper()
	eventually(e.t, "the login's level and rate are known", func() bool {
		login := e.login("claude", onlyClaudeLogin)
		return login.Get("used_percent").Raw == fmt.Sprint(claudeUsed) && login.Get("usd_per_percent").Type == ojson.Number
	}, func() string { return e.status("client-manager").Raw + "\n" + e.log.String() })
}

func (e *enforcedGateway) refusal(reason string) ojson.Result {
	e.t.Helper()
	return e.refusalOf("agent", reason)
}

func (e *enforcedGateway) refusalOf(key, reason string) ojson.Result {
	e.t.Helper()
	before := e.fake.claudeCalls.Load()
	status, header, body := e.answer("/v1/messages", "client-"+key, claudeCall)
	if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" {
		e.t.Fatalf("%d %v %s\n%s", status, header, body.Raw, e.status("client-manager").Raw)
	}
	for field, want := range map[string]string{"type": rateLimitError, "code": "gateway_key_budget", "key": key, "reason": reason} {
		if got := body.Get("error." + field).String(); got != want {
			e.t.Errorf("%s: %q, want %q in %s", field, got, want, body.Raw)
		}
	}
	if e.fake.claudeCalls.Load() != before {
		e.t.Error("a refused call went upstream")
	}
	return body.Get("error")
}

func (e *enforcedGateway) opensWithin(refusal ojson.Result, atLeast, atMost time.Duration) {
	e.t.Helper()
	opens, err := time.Parse(time.RFC3339, refusal.Get("retry_at").String())
	if left := time.Until(opens); err != nil || left < atLeast || left > atMost {
		e.t.Errorf("opens in %s, want %s to %s: %s", left, atLeast, atMost, refusal.Raw)
	}
}

func TestAHoldOnARealLevelRefusesAKeyWithoutAGuarantee(t *testing.T) {
	t.Parallel()
	const usedUntilOnlyTheHoldIsLeft, plentyLeft = 90, 20
	e := startEnforcedGateway(t, "when-ready", "free", usedUntilOnlyTheHoldIsLeft)
	e.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	if claude := e.provider("claude"); claude.Get("enforcing").Raw != "false" {
		t.Errorf("before the error check passed: %s", claude.Raw)
	}

	e.configure(t, "on", "free")
	eventually(t, "budgets are enforced", func() bool { return e.provider("claude").Get("enforcing").Bool() }, func() string { return e.status("client-manager").Raw })
	e.opensWithin(e.refusal("hold"), time.Minute, 25*time.Hour)
	if held := e.login("claude", onlyClaudeLogin).Get("held_percent").Float(); held < 10 {
		t.Errorf("held: %v percent, want at least the 10 that are left", held)
	}
	e.mustCall("/v1/messages", "client-product", claudeCall, nil)

	e.fake.claudeUsed.Store(plentyLeft)
	e.pollAgainIntoAnotherHistory(t, "on", "free")
	e.untilLevelIs(plentyLeft)
	e.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	e.checkLog()
}

func TestAnEmptyPotOnARealPaceRefusesALimitedKey(t *testing.T) {
	t.Parallel()
	const percentUsed = 20
	e := startEnforcedGateway(t, "on", "limited", percentUsed)
	eventually(t, "the pot is there", func() bool { return e.provider("claude").Get("pot.usd").Float() > 0 }, func() string { return e.status("client-manager").Raw })
	claude := e.provider("claude")
	pace, full := claude.Get("pace_usd_per_hour").Float(), claude.Get("pot.usd").Float()
	if hoursOfPace := full / pace; hoursOfPace < 11 || hoursOfPace > 12.1 {
		t.Errorf("a full pot holds %.1f hours of pace: %s", hoursOfPace, claude.Raw)
	}

	callsInThePot := int(full/enforcedUSDPerCall) + 1
	for call := range callsInThePot {
		e.mustCall("/v1/messages", "client-agent", claudeCall, nil)
		eventually(t, "the call is charged", func() bool {
			return e.used("agent").Get("today.usd").Float() == float64((call+1)*enforcedUSDPerCall)
		}, func() string { return e.used("agent").Raw })
	}
	eventually(t, "the pot is empty", func() bool { return e.provider("claude").Get("pot.usd").Float() <= 0 }, func() string { return e.provider("claude").Raw })
	e.opensWithin(e.refusal("pace"), time.Minute, 12*time.Hour)
	if claude = e.provider("claude"); claude.Get("pot.opens_at").Type != ojson.String {
		t.Errorf("the pot doesn't say when it opens: %s", claude.Raw)
	}
	e.mustCall("/v1/messages", "client-product", claudeCall, nil)

	e.configure(t, "off", "limited")
	eventually(t, "budgets are off", func() bool { return !e.provider("claude").Get("enforcing").Bool() })
	e.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	e.checkLog()
}

func (e *enforcedGateway) checkLog() {
	e.t.Helper()
	upstreamsOwnLinesNameTheLoginFile := []string{"was superseded during computation", "auth unavailable: ", "upstream execution failed: "}
	for line := range strings.Lines(e.log.String()) {
		never := []string{"panic", "DATA RACE", "made-up-token", "client-agent", "client-manager", "client-product", "client-long"}
		if !slices.ContainsFunc(upstreamsOwnLinesNameTheLoginFile, func(own string) bool { return strings.Contains(line, own) }) {
			never = append(never, "anna@", "bert@")
		}
		for _, secret := range never {
			if strings.Contains(line, secret) {
				e.t.Errorf("%q is in the log: %s", secret, line)
			}
		}
	}
}

func TestARouteThatIsServedElsewhereLeavesNoLastRefusal(t *testing.T) {
	t.Parallel()
	e := startEnforcedGateway(t, "on", "limited", percentUsedWithAFullPot)
	eventually(t, "budgets are enforced", func() bool { return e.provider("claude").Get("pot").IsObject() }, func() string { return e.status("client-manager").Raw })
	if shown := e.used("agent").Get("last_refused").Raw; shown != "[]" {
		t.Errorf("before any refusal: %s", shown)
	}
	e.emptyThePot()
	e.refusal("pace")
	last := e.used("agent").Get("last_refused")
	if last.Get("#").Int() != 1 || last.Get("0.provider").String() != "claude" || last.Get("0.model").String() != "claude-opus-5-5" || last.Get("0.reason").String() != "pace" {
		t.Errorf("%s", last.Raw)
	}

	e.files.edit(t, noRoutes, claudeAndCodexRoutes)
	servedByCodex := func() bool {
		status, _ := e.call(http.MethodPost, "/v1/messages", "client-agent", claudeCall, nil)
		return status == http.StatusOK
	}
	eventually(t, "the route goes on to Codex", servedByCodex, e.log.String)
	before := e.used("agent")
	for range 3 {
		if !servedByCodex() {
			t.Error("the route stopped")
		}
	}
	if after := e.used("agent"); after.Get("last_refused").Raw != before.Get("last_refused").Raw || after.Get("refused").Raw != before.Get("refused").Raw {
		t.Errorf("before %s %s, after %s %s", before.Get("last_refused").Raw, before.Get("refused").Raw, after.Get("last_refused").Raw, after.Get("refused").Raw)
	}

	e.restart(syscall.SIGTERM)
	eventually(t, "the day's counts are back", func() bool { return e.used("agent").Get("refused.pace").Int() > 0 }, func() string { return e.used("agent").Raw })
	if shown := e.used("agent").Get("last_refused").Raw; shown != "[]" {
		t.Errorf("after a restart: %s", shown)
	}
}
