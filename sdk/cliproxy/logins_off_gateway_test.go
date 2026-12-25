package cliproxy

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

const (
	everyClaudeLoginIsOff = "Gateway: every Claude login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."
	everyCodexLoginIsOff  = "Gateway: every Codex login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."
	websocketModelMissing = `{"type":"response.create","model":"gpt-62-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
)

func (f gatewayFiles) login(t *testing.T, provider, name string, switchedOff bool) {
	t.Helper()
	dir := filepath.Join(f.dir, "auths")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"type":%q,"email":"%s@example.com","access_token":"made-up","refresh_token":"made-up","expired":"2099-01-01T00:00:00Z","proxy_url":%q,"disabled":%t}`, provider, name, nowhere, switchedOff)
	if err := os.WriteFile(filepath.Join(dir, provider+"-"+name+".json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f gatewayFiles) withLoginsForKeys(t *testing.T, upstream string) {
	t.Helper()
	f.edit(t, `  claude:
    - name: claude-made-up
      base-url: `+upstream+`
      keys:
        - {api-key: upstream-limited, priority: 2}
        - {api-key: upstream-good, priority: 1}
  codex:
    - name: codex-made-up
      base-url: `+upstream+`
      keys: [{api-key: upstream-codex}]
`, "")
}

func checkLoginsOff(t *testing.T, refusal ojson.Result, errorType, provider, message string) {
	t.Helper()
	for field, want := range map[string]string{"type": errorType, "code": "gateway_logins_off", "provider": provider, "message": message} {
		if got := refusal.Get(field).String(); got != want {
			t.Errorf("%s: %q, want %q: %s", field, got, want, refusal.Raw)
		}
	}
}

func onAnotherModel(calls []pathCall, model string) (changed []pathCall) {
	for _, call := range calls {
		for _, old := range []string{"claude-opus-5-5", "gpt-6.2-sol"} {
			call.path, call.body = strings.Replace(call.path, old, model, 1), strings.Replace(call.body, old, model, 1)
		}
		changed = append(changed, call)
	}
	return changed
}

func TestEveryPathSaysThatEveryLoginIsSwitchedOff(t *testing.T) {
	upstream, _ := fakeUpstream(t)
	messages := append(slices.Clone(messagesCalls), pathCall{"/v1/messages/count_tokens", claudeCall})
	other := slices.DeleteFunc(slices.Clone(otherCalls), func(call pathCall) bool {
		return strings.Contains(call.body, "house-model") || call.path == "/muse-code/search"
	})
	for name, block := range map[string]string{"without a budgets block": "", "with one": "budgets"} {
		t.Run(name, func(t *testing.T) {
			files := gatewayIn(t, upstream, "")
			if block != "" {
				files.write(t, upstream, files.block())
			}
			files.withLoginsForKeys(t, upstream)
			for _, provider := range []string{"claude", "codex"} {
				files.login(t, provider, "one", true)
				files.login(t, provider, "two", true)
			}
			g := files.startServing(t, "house-model")
			for _, group := range []struct {
				calls              []pathCall
				status             int
				envelope, errorTyp string
			}{
				{messages, http.StatusForbidden, "error", "permission_error"},
				{codexCalls, http.StatusBadRequest, "", "invalid_request_error"},
				{other, http.StatusServiceUnavailable, "", "api_error"},
			} {
				for _, call := range group.calls {
					t.Run(call.path, func(t *testing.T) {
						status, header, body := g.answer(call.path, "client-agent", call.body)
						if status != group.status || header.Get("X-Should-Retry") != "false" || header.Get("Retry-After") != "" || !strings.HasPrefix(header.Get("Content-Type"), "application/json") {
							t.Errorf("%d %v %s", status, header, body.Raw)
						}
						if body.Get("type").String() != group.envelope {
							t.Errorf("the envelope: %s", body.Raw)
						}
						provider, message := "claude", everyClaudeLoginIsOff
						if strings.Contains(call.body, "gpt-") {
							provider, message = "codex", everyCodexLoginIsOff
						}
						checkLoginsOff(t, body.Get("error"), group.errorTyp, provider, message)
					})
				}
			}
			for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
				frame := turn(t, g.websocket(path, "client-agent"), websocketTurn)
				if frame.Get("type").String() != "error" || frame.Get("status").Int() != http.StatusBadRequest || frame.Get("headers.x-should-retry").String() != "false" {
					t.Errorf("%s: %s", path, frame.Raw)
				}
				checkLoginsOff(t, frame.Get("error"), "invalid_request_error", "codex", everyCodexLoginIsOff)

				typo := g.websocket(path, "client-agent")
				if err := typo.WriteMessage(websocket.TextMessage, []byte(websocketModelMissing)); err != nil {
					t.Fatal(err)
				}
				if _, answer, err := typo.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
					t.Errorf("%s, a typo closes the connection: %s %v", path, answer, err)
				}
			}
			for _, call := range onAnotherModel(slices.Concat(messages, codexCalls, other), "made-up-model") {
				if _, _, body := g.answer(call.path, "client-agent", call.body); strings.Contains(body.Raw, "switched off") != (call.path == "/v1/live") {
					t.Errorf("%s, a typo: %s", call.path, body.Raw)
				}
			}
			g.mustCall("/v1/chat/completions", "client-agent", houseCall, nil)
			if _, _, body := g.answer("/muse-code/search", "client-agent", `{"query":"hi"}`); strings.Contains(body.Raw, "switched off") {
				t.Errorf("Meta has no switch here: %s", body.Raw)
			}
		})
	}
}

func (g *gateway) switchInTheDashboard(password, login string, off bool) {
	g.t.Helper()
	if status, body := g.call(http.MethodPatch, "/v0/management/auth-files/status", password, fmt.Sprintf(`{"name":%q,"disabled":%t}`, login, off), nil); status != http.StatusOK {
		g.t.Fatalf("the dashboard's switch: %d %s", status, body)
	}
}

func TestSwitchingTheLastLoginOffAndOnAgain(t *testing.T) {
	const password = "made-up-password"
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"MANAGEMENT_PASSWORD=" + password}
	files.withLoginsForKeys(t, upstream)
	files.login(t, "claude", "one", true)
	files.login(t, "claude", "two", false)
	g := files.startServing(t, "house-model", "claude-opus-5-5")
	says := func() bool {
		_, body := g.call(http.MethodPost, "/v1/messages", "client-agent", claudeCall, nil)
		return strings.Contains(body, everyClaudeLoginIsOff)
	}
	if says() {
		t.Error("one login is on")
	}
	if !strings.Contains(g.log.String(), "proxyconnect") || strings.Contains(g.log.String(), "nvalid bearer") {
		t.Fatalf("a made-up login must not leave this machine:\n%s", g.log)
	}
	g.switchInTheDashboard(password, "claude-two.json", true)
	eventually(t, "the last login goes off", says, g.log.String)
	g.switchInTheDashboard(password, "claude-one.json", false)
	eventually(t, "a login comes back", func() bool { return !says() }, g.log.String)
}

func TestARouteWhoseFirstModelLostEveryLoginNamesNoProviderWhileTheNextIsOn(t *testing.T) {
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.withLoginsForKeys(t, upstream)
	files.edit(t, "routing:\n", "model-routing: {enabled: true, routes: [{model: claude-opus-5-5, fallbacks: [{model: gpt-6.2-sol}]}]}\nrouting:\n")
	files.login(t, "claude", "one", true)
	files.login(t, "codex", "one", false)
	g := files.startServing(t, "house-model", "gpt-6.2-sol")
	status, body := g.call(http.MethodPost, "/v1/messages", "client-agent", claudeCall, nil)
	if status != http.StatusBadRequest || !strings.Contains(body, "unknown provider for model claude-opus-5-5") {
		t.Errorf("%d %s", status, body)
	}
}
