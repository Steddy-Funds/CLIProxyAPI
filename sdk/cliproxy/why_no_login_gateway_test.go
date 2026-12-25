package cliproxy

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

const (
	noRoutes             = "routing:\n"
	claudeAndCodexRoutes = "model-routing: {enabled: true, routes: [{model: claude-opus-5-5, fallbacks: [{model: gpt-6.2-sol}]}, {model: gpt-6.2-sol, fallbacks: [{model: claude-opus-5-5}]}]}\nrouting:\n"
	codexOnlyRoute       = "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, fallbacks: [{model: gpt-6-luna}]}]}\nrouting:\n"
	noLoginAndNoReason   = "auth_unavailable: no auth available ("
)

type noLoginGateway struct {
	*gateway
	fake *fakeProviders
}

func startNoLoginGateway(t *testing.T, routing string, claudeSays, codexSays int32, claudeIsOff bool) noLoginGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.withLoginsForKeys(t, upstream)
	files.edit(t, noRoutes, routing)
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, claudeIsOff)
	models := []string{"house-model", "gpt-6.2-sol"}
	if !claudeIsOff {
		models = append(models, "claude-opus-5-5")
	}
	fake.claudeSays.Store(claudeSays)
	fake.codexSays.Store(codexSays)
	return noLoginGateway{files.startServing(t, models...), fake}
}

func (g noLoginGateway) untilNoLoginIsLeft(calls ...pathCall) {
	g.t.Helper()
	for _, call := range calls {
		var body ojson.Result
		eventually(g.t, "no login is left for "+call.path, func() bool {
			var status int
			status, _, body = g.answer(call.path, "client-agent", call.body)
			return status == http.StatusServiceUnavailable && strings.Contains(body.Raw, "no auth available")
		}, func() string { return body.Raw })
	}
}

func (g noLoginGateway) usedUp(names, provider, model string) func(string) bool {
	return func(message string) bool {
		start := fmt.Sprintf("auth_unavailable: Gateway: every %s login has used up its limit: no auth available (providers=%s, model=%s). Opens %s. (reset after ",
			names, provider, model, g.fake.opensAt.UTC().Format("2006-01-02 15:04Z"))
		left := resetPart.FindStringSubmatch(message)
		if !strings.HasPrefix(message, start) || left == nil {
			return false
		}
		wait, err := time.ParseDuration(left[1])
		return err == nil && time.Until(g.fake.opensAt)-wait < time.Minute && wait-time.Until(g.fake.opensAt) < time.Minute
	}
}

func onRoutedPaths() []pathCall {
	return slices.Concat(messagesCalls, codexCalls[:5], []pathCall{{"/v1/chat/completions", `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`}})
}

func TestEveryRoutedPathSaysWhenAUsedUpLoginOpens(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, claudeAndCodexRoutes, aLoginIsUsedUp, aLoginIsUsedUp, false)
	g.untilNoLoginIsLeft(pathCall{"/v1/messages", claudeCall}, pathCall{"/v1/responses", codexCall})
	calls := g.fake.claudeCalls.Load()
	for _, call := range onRoutedPaths() {
		provider, model := "claude", "claude-opus-5-5"
		if strings.Contains(call.body, "gpt-") {
			provider, model = "codex", "gpt-6.2-sol"
		}
		status, header, body := g.answer(call.path, "client-agent", call.body)
		if status != http.StatusServiceUnavailable || header.Get("Retry-After") != "" {
			t.Errorf("%s: %d %v %s", call.path, status, header, body.Raw)
		}
		if message := body.Get("error.message").String(); !g.usedUp("Claude and Codex", provider, model)(message) {
			t.Errorf("%s: %s", call.path, body.Raw)
		}
	}
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		conn := g.websocket(path, "client-agent")
		if err := conn.WriteMessage(websocket.TextMessage, []byte(websocketTurn)); err != nil {
			t.Fatal(err)
		}
		if _, answer, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
			t.Errorf("%s, the client is left to reconnect, as before: %s %v", path, answer, err)
		}
	}
	if g.fake.claudeCalls.Load() != calls {
		t.Error("a call went upstream")
	}
}

func TestTheReasonNoLoginCanServe(t *testing.T) {
	t.Parallel()
	const claude, codex = "auth_unavailable: Gateway: every Claude login needs a new sign-in: no auth available (providers=claude, model=claude-opus-5-5; last upstream error: ", "auth_unavailable: Gateway: every Codex login needs a new sign-in: no auth available (providers=codex, model=gpt-6.2-sol)"
	for name, state := range map[string]struct {
		routing               string
		claudeSays, codexSays int32
		claudeIsOff           bool
		call                  pathCall
		says                  func(noLoginGateway) func(string) bool
	}{
		"one provider on the route is used up": {codexOnlyRoute, aLoginServes, aLoginIsUsedUp, false, pathCall{"/v1/responses", codexCall}, usedUpCodex},
		"one provider on the route is refused": {codexOnlyRoute, aLoginServes, aLoginIsSignedOut, false, pathCall{"/v1/responses", codexCall}, exactly(codex)},
		"some of each and only Codex opens":    {claudeAndCodexRoutes, aLoginIsSignedOut, aLoginIsUsedUp, false, pathCall{"/v1/responses", codexCall}, usedUpCodex},
		"a switched-off login is left out":     {claudeAndCodexRoutes, aLoginServes, aLoginIsUsedUp, true, pathCall{"/v1/responses", codexCall}, usedUpCodex},
		"no route is refused":                  {noRoutes, aLoginIsSignedOut, aLoginServes, false, pathCall{"/v1/messages", claudeCall}, startingWith(claude)},
		"a short cooldown for an error":        {codexOnlyRoute, aLoginServes, aLoginFails, false, pathCall{"/v1/responses", codexCall}, startingWith(noLoginAndNoReason)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startNoLoginGateway(t, state.routing, state.claudeSays, state.codexSays, state.claudeIsOff)
			g.untilNoLoginIsLeft(state.call)
			_, _, body := g.answer(state.call.path, "client-agent", state.call.body)
			if message := body.Get("error.message").String(); !state.says(g)(message) {
				t.Error(body.Raw)
			}
		})
	}
}

func usedUpCodex(g noLoginGateway) func(string) bool {
	return g.usedUp("Codex", "codex", "gpt-6.2-sol")
}

func exactly(want string) func(noLoginGateway) func(string) bool {
	return func(noLoginGateway) func(string) bool { return func(message string) bool { return message == want } }
}

func startingWith(want string) func(noLoginGateway) func(string) bool {
	return func(noLoginGateway) func(string) bool {
		return func(message string) bool { return strings.HasPrefix(message, want) }
	}
}

func TestWithoutARouteTheCooldownAnswerStays(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, noRoutes, aLoginIsUsedUp, aLoginIsUsedUp, false)
	for _, call := range []pathCall{{"/v1/messages", claudeCall}, {"/v1/responses", codexCall}} {
		_, _, _ = g.answer(call.path, "client-agent", call.body)
		status, header, body := g.answer(call.path, "client-agent", call.body)
		if message := body.Get("error.message").String(); status != http.StatusTooManyRequests || header.Get("Retry-After") == "" || !strings.HasPrefix(message, "All credentials for model ") || strings.Contains(message, "Gateway:") {
			t.Errorf("%s: %d %v %s", call.path, status, header, body.Raw)
		}
	}
}
