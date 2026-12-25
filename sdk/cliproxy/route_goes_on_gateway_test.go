package cliproxy

import (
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
	claudeKeysPart = `  claude:
    - name: claude-made-up
      base-url: UPSTREAM
      keys:
        - {api-key: upstream-limited, priority: 2}
        - {api-key: upstream-good, priority: 1}
`
	codexKeysPart = `  codex:
    - name: codex-made-up
      base-url: UPSTREAM
      keys: [{api-key: upstream-codex}]
`
	bothAreOff = "Gateway: every Claude and Codex login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."
)

var (
	routedClaudeCalls = append(slices.Clone(messagesCalls),
		pathCall{"/v1/chat/completions", `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`},
		pathCall{"/v1/chat/completions", `{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		pathCall{"/v1/completions", `{"model":"claude-opus-5-5","prompt":"hi"}`},
		pathCall{"/v1beta/models/claude-opus-5-5:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		pathCall{"/v1beta/models/claude-opus-5-5:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`})
	routedCodexCalls = codexCalls[:5]
	countTokens      = pathCall{"/v1/messages/count_tokens", claudeCall}
	codexSearch      = pathCall{"/backend-api/codex/alpha/search", `{"id":"s1","model":"gpt-6.2-sol","query":"hi"}`}
)

func routedGateway(t *testing.T, upstream string, budgets bool, switchedOff ...string) gatewayFiles {
	t.Helper()
	files := gatewayIn(t, upstream, "")
	if budgets {
		files.write(t, upstream, files.block())
	}
	files.edit(t, noRoutes, claudeAndCodexRoutes)
	for _, provider := range switchedOff {
		part := map[string]string{"claude": claudeKeysPart, "codex": codexKeysPart}[provider]
		files.edit(t, strings.Replace(part, "UPSTREAM", upstream, 1), "")
		files.login(t, provider, "one", true)
		files.login(t, provider, "two", true)
	}
	return files
}

func eachBudgetsBlock(t *testing.T, check func(t *testing.T, budgets bool)) {
	for name, budgets := range map[string]bool{"without a budgets block": false, "with one": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check(t, budgets)
		})
	}
}

func TestARouteGoesOnWhenItsFirstModelIsSwitchedOff(t *testing.T) {
	t.Parallel()
	eachBudgetsBlock(t, func(t *testing.T, budgets bool) {
		upstream, attempts := fakeUpstream(t)
		served := func(g *gateway, calls []pathCall) {
			t.Helper()
			for _, call := range calls {
				before := attempts.Load()
				if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK || attempts.Load() == before {
					t.Errorf("%s: %d %s", call.path, status, body)
				}
			}
		}
		claudeOff := routedGateway(t, upstream, budgets, "claude").startServing(t, "house-model", "gpt-6.2-sol")
		served(claudeOff, routedClaudeCalls)
		status, _, body := claudeOff.answer(countTokens.path, "client-agent", countTokens.body)
		if status != http.StatusForbidden {
			t.Errorf("%d", status)
		}
		checkLoginsOff(t, body.Get("error"), "permission_error", "claude", everyClaudeLoginIsOff)

		codexOff := routedGateway(t, upstream, budgets, "codex").startServing(t, "house-model", "claude-opus-5-5")
		served(codexOff, routedCodexCalls)
		status, _, body = codexOff.answer(codexSearch.path, "client-agent", codexSearch.body)
		if status != http.StatusBadRequest {
			t.Errorf("%d", status)
		}
		checkLoginsOff(t, body.Get("error"), "invalid_request_error", "codex", everyCodexLoginIsOff)
		for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
			if last := turn(t, codexOff.websocket(path, "client-agent"), websocketTurn); last.Get("type").String() != "response.completed" {
				t.Errorf("%s: %s", path, last.Raw)
			}
		}
	})
}

func TestALoginSwitchedOffByHandStaysSoWhenItsSignInIsRefused(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	t.Parallel()
	const password, codexLogin = "made-up-password", "codex-bert@example.com.json"
	for name, expiredWhileOff := range map[string]bool{"switched off and refused": true, "refused and switched off": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream, attempts := fakeUpstream(t)
			fake := fakeProvidersBehindAProxy(t)
			fake.codexSays.Store(aLoginIsSignedOut)
			files := gatewayIn(t, upstream, "")
			files.env = []string{"SSL_CERT_FILE=" + fake.certFile, "MANAGEMENT_PASSWORD=" + password}
			files.edit(t, noRoutes, claudeAndCodexRoutes)
			files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
			files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, expiredWhileOff)
			if expiredWhileOff {
				files.expireLogin(t, codexLogin)
			}
			g := files.startServing(t, "house-model", "claude-opus-5-5")
			if !expiredWhileOff {
				g.untilRefused(routedCodexCalls[0])
				g.switchInTheDashboard(password, codexLogin, true)
			}
			var login ojson.Result
			eventually(t, "the login is off and its sign-in is refused", func() bool {
				_, listed := g.call(http.MethodGet, "/v8/management/credentials", password, "", nil)
				login = ojson.Get(listed, `files.#(name=="`+codexLogin+`")`)
				return login.Get("disabled").Bool() && login.Get("requires_sign_in").Bool()
			}, func() string { return login.Raw })
			eventually(t, "Codex's models are gone", func() bool {
				_, listed := g.call(http.MethodGet, "/v1/models", "client-agent", "", nil)
				return !strings.Contains(listed, "gpt-6.2-sol")
			})
			for _, call := range routedCodexCalls {
				before := attempts.Load()
				if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK || attempts.Load() == before {
					t.Errorf("%s: %d %s", call.path, status, body)
				}
			}
			status, _, body := g.answer(codexSearch.path, "client-agent", codexSearch.body)
			if status != http.StatusBadRequest {
				t.Errorf("%d", status)
			}
			checkLoginsOff(t, body.Get("error"), "invalid_request_error", "codex", everyCodexLoginIsOff)
		})
	}
}

func TestARouteGoesOnWhenItsFirstLoginIsOnHold(t *testing.T) {
	t.Parallel()
	const claudeLogin = "claude-anna@example.com.json"
	eachBudgetsBlock(t, func(t *testing.T, budgets bool) {
		upstream, attempts := fakeUpstream(t)
		fake := fakeProvidersBehindAProxy(t)
		fake.accountOnHold.Store(true)
		fake.claudeSays.Store(aLoginIsSignedOut)
		files := routedGateway(t, upstream, budgets)
		files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
		files.edit(t, strings.Replace(claudeKeysPart, "UPSTREAM", upstream, 1), "")
		files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
		heldSince := func(g *gateway) string {
			t.Helper()
			noted := func() ojson.Result { return ojson.GetBytes(files.readLogin(t, claudeLogin), "given_up") }
			eventually(t, "it is noted", func() bool { return noted().Get("reason").String() == "account_on_hold" }, g.log.String)
			return noted().Get("since").String()
		}
		served := func(g *gateway) {
			t.Helper()
			for _, call := range routedClaudeCalls {
				before := attempts.Load()
				if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK || attempts.Load() == before {
					t.Errorf("%s: %d %s", call.path, status, body)
				}
			}
		}
		g := files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5")
		eventually(t, "the login is put on hold", func() bool {
			_, _ = g.call(http.MethodPost, routedClaudeCalls[0].path, "client-agent", routedClaudeCalls[0].body, nil)
			return ojson.GetBytes(files.readLogin(t, claudeLogin), "disabled").Bool()
		}, g.log.String)
		served(g)
		since := heldSince(g)
		g.end(syscall.SIGTERM)

		g = files.startServing(t, "house-model", "gpt-6.2-sol")
		served(g)
		if after := heldSince(g); after != since || since == "" {
			t.Errorf("held since %q, after a restart since %q", since, after)
		}
		g.end(syscall.SIGTERM)

		files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
		files.login(t, "codex", "one", true)
		g = files.startServing(t, "house-model")
		for _, call := range routedClaudeCalls {
			if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusServiceUnavailable || strings.Contains(body, "switched off") {
				t.Errorf("%s with nothing left on the route: %d %s", call.path, status, body)
			}
		}
	})
}

func TestSinceWhenALoginNeedsASignInIsKeptInItsFile(t *testing.T) {
	t.Parallel()
	const codexLogin = "codex-bert@example.com.json"
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsSignedOut)
	files := routedGateway(t, upstream, false)
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	noted := func() ojson.Result { return ojson.GetBytes(files.readLogin(t, codexLogin), "given_up") }

	g := files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5")
	g.untilRefused(routedCodexCalls[0])
	eventually(t, "it is noted", func() bool { return noted().Get("reason").String() == "sign_in" }, g.log.String)
	g.end(syscall.SIGTERM)
	const longAgo = "2026-12-01T08:00:00Z"
	login, err := ojson.SetBytes(files.readLogin(t, codexLogin), "given_up.since", longAgo)
	if err != nil {
		t.Fatal(err)
	}
	files.writeLogin(t, codexLogin, login)

	g = files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5")
	g.untilRefused(routedCodexCalls[0])
	for _, call := range routedCodexCalls {
		if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK {
			t.Errorf("%s: %d %s", call.path, status, body)
		}
	}
	g.end(syscall.SIGTERM)
	if note := noted(); note.Get("reason").String() != "sign_in" || note.Get("since").String() != longAgo {
		t.Errorf("%s", note.Raw)
	}
}

func (f gatewayFiles) readLogin(t *testing.T, name string) []byte {
	t.Helper()
	login, err := os.ReadFile(filepath.Join(f.dir, "auths", name))
	if err != nil {
		t.Fatal(err)
	}
	return login
}

func (f gatewayFiles) writeLogin(t *testing.T, name string, login []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "auths", name), login, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f gatewayFiles) expireLogin(t *testing.T, name string) {
	t.Helper()
	f.setInLogin(t, name, "expired", time.Now().Add(-time.Hour).Format(time.RFC3339))
}

func (f gatewayFiles) setInLogin(t *testing.T, name, field string, value any) {
	t.Helper()
	login, err := ojson.SetBytes(f.readLogin(t, name), field, value)
	if err != nil {
		t.Fatal(err)
	}
	f.writeLogin(t, name, login)
}

func (g *gateway) untilRefused(call pathCall) {
	g.t.Helper()
	eventually(g.t, "a sign-in is refused", func() bool {
		_, _ = g.call(http.MethodPost, call.path, "client-agent", call.body, nil)
		return strings.Contains(g.log.String(), "invalid_grant")
	}, g.log.String)
}

func TestEveryModelOnTheRouteSwitchedOff(t *testing.T) {
	t.Parallel()
	eachBudgetsBlock(t, func(t *testing.T, budgets bool) {
		upstream, _ := fakeUpstream(t)
		files := routedGateway(t, upstream, budgets, "claude", "codex")
		if budgets {
			files.edit(t, "{name: agent, mode: free, ", "{name: agent, mode: spare, ")
		}
		g := files.startServing(t, "house-model")
		check := func(call pathCall, wantStatus int, errorType string) {
			t.Helper()
			status, header, body := g.answer(call.path, "client-agent", call.body)
			if status != wantStatus || header.Get("X-Should-Retry") != "false" || header.Get("Retry-After") != "" {
				t.Errorf("%s: %d %v %s", call.path, status, header, body.Raw)
			}
			checkLoginsOff(t, body.Get("error"), errorType, "claude,codex", bothAreOff)
		}
		for _, call := range routedClaudeCalls {
			if strings.HasPrefix(call.path, "/v1/messages") {
				check(call, http.StatusForbidden, "permission_error")
			} else {
				check(call, http.StatusServiceUnavailable, "api_error")
			}
		}
		for _, call := range routedCodexCalls {
			check(call, http.StatusBadRequest, "invalid_request_error")
		}
		for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
			checkLoginsOff(t, turn(t, g.websocket(path, "client-agent"), websocketTurn).Get("error"), "invalid_request_error", "claude,codex", bothAreOff)
		}
		for _, call := range onAnotherModel(slices.Concat(routedClaudeCalls, routedCodexCalls), "made-up-model") {
			if status, _, body := g.answer(call.path, "client-agent", call.body); status != http.StatusBadRequest || !strings.Contains(body.Raw, "unknown provider for model made-up-model") {
				t.Errorf("%s, a name no login has: %d %s", call.path, status, body.Raw)
			}
		}
	})
}

func TestNoCallFailsWhileTheRoutesFirstLoginIsSwitchedOffAndOn(t *testing.T) {
	t.Parallel()
	const password = "made-up-password"
	upstream, codexAttempts := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	files := routedGateway(t, upstream, false)
	files.edit(t, strings.Replace(claudeKeysPart, "UPSTREAM", upstream, 1), "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile, "MANAGEMENT_PASSWORD=" + password}
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	g := files.startServing(t, "house-model", "gpt-6.2-sol", "claude-opus-5-5")
	servedByClaude := func() bool {
		t.Helper()
		claude, codex := fake.claudeCalls.Load(), codexAttempts.Load()
		status, _, body := g.answer("/v1/messages", "client-agent", claudeCall)
		byClaude, byCodex := fake.claudeCalls.Load() > claude, codexAttempts.Load() > codex
		if status != http.StatusOK || body.Get("type").Type != ojson.String || byClaude == byCodex {
			t.Errorf("%d, by Claude %t, by Codex %t: %s", status, byClaude, byCodex, body.Raw)
		}
		return byClaude
	}
	if !servedByClaude() {
		t.Error("the route's first model is on")
	}
	g.switchInTheDashboard(password, "claude-anna@example.com.json", true)
	eventually(t, "the route goes on to Codex", func() bool { return !servedByClaude() }, g.log.String)
	for range 5 {
		if servedByClaude() {
			t.Error("a switched-off login served")
		}
	}
	g.switchInTheDashboard(password, "claude-anna@example.com.json", false)
	eventually(t, "Claude is first again", servedByClaude, g.log.String)
	switched := make(chan struct{})
	go func() {
		defer close(switched)
		for range 5 {
			g.switchInTheDashboard(password, "claude-anna@example.com.json", true)
			g.switchInTheDashboard(password, "claude-anna@example.com.json", false)
		}
	}()
	for switching := true; switching; {
		servedByClaude()
		select {
		case <-switched:
			switching = false
		default:
		}
	}
}
