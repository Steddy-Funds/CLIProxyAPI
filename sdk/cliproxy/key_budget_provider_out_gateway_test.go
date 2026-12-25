package cliproxy

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func providersOutGateway(t *testing.T, routing string, claudeSays, codexSays int32) noLoginGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.claudeSays.Store(claudeSays)
	fake.codexSays.Store(codexSays)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.withLoginsForKeys(t, upstream)
	files.edit(t, noRoutes, routing)
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	return noLoginGateway{files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5"), fake}
}

func (g noLoginGateway) emptyOn(provider, model string) bool {
	for _, entry := range g.used("agent").Get("last_refused").Array() {
		retryAt, err := time.Parse(time.RFC3339, entry.Get("retry_at").String())
		if entry.Get("provider").String() == provider && entry.Get("model").String() == model && entry.Get("reason").String() == "empty" &&
			err == nil && retryAt.Sub(g.fake.opensAt).Abs() < time.Minute {
			return true
		}
	}
	return false
}

func TestAUsedUpProviderIsListedAsEmptyOnEveryPath(t *testing.T) {
	t.Parallel()
	const live = `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-realtime"}}`
	for name, group := range map[string]struct {
		routing, provider, model string
		calls                    []pathCall
	}{
		"Codex":                   {noRoutes, "codex", "gpt-6.2-sol", append(codexCalls[:5:5], onOtherPaths()[4])},
		"Codex on a route":        {codexOnlyRoute, "codex", "gpt-6.2-sol", codexCalls[:5]},
		"Claude":                  {noRoutes, "claude", "claude-opus-5-5", onOtherPaths()[:4]},
		"after another call":      {noRoutes, "codex", "gpt-6.2-sol", []pathCall{codexCalls[5], {"/v1/alpha/search", codexCalls[5].body}}},
		"live after another call": {noRoutes, "codex", "gpt-realtime", []pathCall{{"/v1/live", live}}},
	} {
		for i, call := range group.calls {
			t.Run(fmt.Sprint(name, " ", i, call.path), func(t *testing.T) {
				t.Parallel()
				g := providersOutGateway(t, group.routing, aLoginIsUsedUp, aLoginIsUsedUp)
				if strings.HasSuffix(name, "after another call") {
					g.answer("/v1/responses", "client-product", codexCall)
				}
				if listed := g.used("agent").Get("last_refused").Raw; listed != "[]" {
					t.Fatalf("before any call: %s", listed)
				}
				for _, when := range []string{"the call that uses the login up", "the one after it"} {
					status, _, body := g.answer(call.path, "client-agent", call.body)
					if !g.emptyOn(group.provider, group.model) {
						t.Errorf("%s: %d %s, listed %s", when, status, body.Raw, g.used("agent").Get("last_refused").Raw)
					}
				}
				if own := g.status("client-agent"); own.Get("keys.0.last_refused.0.reason").String() != "empty" {
					t.Errorf("the key's own view: %s", own.Get("keys").Raw)
				}
			})
		}
	}
}

func TestAWebsocketTurnOnAUsedUpProviderIsListedAsEmpty(t *testing.T) {
	t.Parallel()
	g := providersOutGateway(t, noRoutes, aLoginServes, aLoginIsUsedUp)
	turn(t, g.websocket("/backend-api/codex/responses", "client-agent"), websocketTurn)
	if !g.emptyOn("codex", "gpt-6.2-sol") {
		t.Errorf("%s", g.used("agent").Get("last_refused").Raw)
	}
}

func TestAUsedUpLoginBesideOneThatNeedsASignInIsListedAsEmpty(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsUsedUp)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.withLoginsForKeys(t, upstream)
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	files.addLogin(t, "codex", "carl@example.com", fake.proxyURL, false)
	files.expireLogin(t, "codex-carl@example.com.json")
	g := noLoginGateway{files.startServing(t, "house-model", "gpt-6.2-sol"), fake}
	g.untilRefused(pathCall{"/v1/responses", codexCall})
	g.answer("/v1/responses", "client-product", codexCall)
	search := strings.Replace(codexCalls[5].body, "gpt-6.2-sol", "gpt-6-luna", 1)
	_, _, body := g.answer(codexCalls[5].path, "client-agent", search)
	if !g.emptyOn("codex", "gpt-6-luna") {
		t.Errorf("%s, listed %s", body.Raw, g.used("agent").Get("last_refused").Raw)
	}
}

func TestWhatIsNotUsedUpIsNotListedAsEmpty(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]struct {
		routing   string
		codexSays int32
	}{
		"a route goes on":     {claudeAndCodexRoutes, aLoginIsUsedUp},
		"it needs a sign-in":  {noRoutes, aLoginIsSignedOut},
		"it fails for a time": {noRoutes, aLoginFails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := providersOutGateway(t, state.routing, aLoginServes, state.codexSays)
			for range 3 {
				g.answer("/v1/responses", "client-agent", codexCall)
			}
			if listed := g.used("agent").Get("last_refused").Raw; listed != "[]" {
				t.Errorf("%s", listed)
			}
		})
	}
}

func TestTheManagerSeesWhichLoginsNeedAPerson(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	t.Parallel()
	const dashboard = "https://dash.example.com/#/logins"
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.accountOnHold.Store(true)
	fake.claudeSays.Store(aLoginIsSignedOut)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.write(t, upstream, files.block()+fmt.Sprintf(`  dashboard-url: %q
observability:
  usage:
    history: {enabled: true, dir: %s}
`, dashboard, filepath.Join(files.dir, "history")))
	files.withLoginsForKeys(t, upstream)
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "dora@example.com", fake.proxyURL, true)
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	const anna, dora, bert = "a…@example.com", "d…@example.com", "b…@example.com"
	since := func(login string) string {
		return ojson.GetBytes(files.readLogin(t, login+"@example.com.json"), "given_up.since").Raw
	}
	fine := map[string]string{"sign_in_needed_since": "null", "provider_hold": "null"}

	g := files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5")
	shown := func() string { return g.status("client-manager").Raw + "\n" + g.log.String() }
	eventually(t, "the logins are listed", func() bool { return g.login("codex", bert).Exists() && g.login("claude", anna).Exists() }, shown)
	g.expect("a Codex login that serves", g.login("codex", bert), fine)
	g.expect("a Claude login not called yet", g.login("claude", anna), fine)
	eventually(t, "the account is on hold", func() bool {
		_, _, _ = g.answer("/v1/messages", "client-agent", claudeCall)
		return g.login("claude", anna).Get("provider_hold").IsObject()
	}, shown)
	fake.accountOnHold.Store(false)
	fake.codexSays.Store(aLoginIsSignedOut)
	eventually(t, "the login needs a sign-in", func() bool {
		_, _, _ = g.answer("/v1/responses", "client-agent", codexCall)
		return g.login("codex", bert).Get("sign_in_needed_since").String() != ""
	}, shown)

	onHold := map[string]string{"enabled": "false", "sign_in_needed_since": "null", "provider_hold.reason": `"account_on_hold"`, "provider_hold.since": since("claude-anna")}
	signedOut := map[string]string{"enabled": "true", "sign_in_needed_since": since("codex-bert"), "provider_hold": "null"}
	check := func(g *gateway) {
		t.Helper()
		g.expect("the account on hold", g.login("claude", anna), onHold)
		g.expect("the login that needs a sign-in", g.login("codex", bert), signedOut)
		g.expect("the login switched off by hand", g.login("claude", dora), fine)
		if address := g.status("client-manager").Get("dashboard_url").String(); address != dashboard {
			t.Errorf("dashboard_url: %q", address)
		}
		if own := g.status("client-agent"); own.Get("dashboard_url").Exists() || strings.Contains(own.Raw, "sign_in_needed_since") || strings.Contains(own.Raw, "provider_hold") {
			t.Errorf("a key that is no manager sees %s", own.Raw)
		}
	}
	check(g)
	g.end(syscall.SIGTERM)

	g = files.startServing(t, "house-model")
	eventually(t, "the logins are listed again", func() bool { return g.login("codex", bert).Exists() && g.login("claude", anna).Exists() }, shown)
	check(g)

	files.edit(t, fmt.Sprintf("  dashboard-url: %q\n", dashboard), "")
	eventually(t, "the address is gone", func() bool { return g.status("client-manager").Get("dashboard_url").Raw == "null" }, shown)
}
