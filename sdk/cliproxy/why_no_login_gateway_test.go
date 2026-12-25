package cliproxy

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	noRoutes             = "routing:\n"
	claudeAndCodexRoutes = "model-routing: {enabled: true, routes: [{model: claude-opus-5-5, fallbacks: [{model: gpt-6.2-sol}]}, {model: gpt-6.2-sol, fallbacks: [{model: claude-opus-5-5}]}]}\nrouting:\n"
	codexOnlyRoute       = "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, fallbacks: [{model: gpt-6-luna}]}]}\nrouting:\n"
	noLoginAndNoReason   = "auth_unavailable: no auth available ("
	coolingDown          = "All credentials for model "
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

func (g noLoginGateway) untilNoLoginIsLeft(calls ...pathCall) (body ojson.Result) {
	g.t.Helper()
	for _, call := range calls {
		eventually(g.t, "no login is left for "+call.path, func() bool {
			var status int
			status, _, body = g.answer(call.path, "client-agent", call.body)
			return status == http.StatusServiceUnavailable && strings.Contains(body.Raw, "no auth available") || strings.HasPrefix(body.Get("error.message").String(), "Gateway: ") || strings.HasPrefix(body.Get("error.message").String(), coolingDown)
		}, func() string { return body.Raw })
	}
	return body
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

func (g noLoginGateway) checkUsedUpOnCodex(names, retryAfter string, refusal ojson.Result) {
	g.t.Helper()
	text := fmt.Sprintf("Gateway: every %s login has used up its limit. Opens %s. (reset after ", names, g.fake.opensAt.UTC().Format("2006-01-02 15:04Z"))
	seconds, err := strconv.ParseInt(retryAfter, 10, 64)
	resetsAt := refusal.Get("resets_at").Int()
	if err != nil || refusal.Get("type").String() != usageLimitReached || refusal.Get("code").String() != usageLimitReached ||
		refusal.Get("resets_in_seconds").Int() != seconds || resetsAt < g.fake.opensAt.Unix()-2 || resetsAt > g.fake.opensAt.Unix()+2 ||
		refusal.Get("retry_at").String() != time.Unix(resetsAt, 0).UTC().Format(time.RFC3339) ||
		refusal.Get("message").String() != text+(time.Duration(seconds)*time.Second).String()+")" {
		g.t.Errorf("Retry-After %q: %s, want %s", retryAfter, refusal.Raw, text)
	}
}

func (g noLoginGateway) checkCodexPaths(names string, calls []pathCall) {
	g.t.Helper()
	for _, call := range calls {
		status, header, body := g.answer(call.path, "client-agent", call.body)
		if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" {
			g.t.Errorf("%s: %d %v", call.path, status, header)
		}
		g.checkUsedUpOnCodex(names, header.Get("Retry-After"), body.Get("error"))
	}
}

func (g noLoginGateway) checkCodexWebsockets(names string) {
	g.t.Helper()
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		for _, before := range [][]string{nil, {websocketPrewarm}} {
			conn := g.websocket(path, "client-agent")
			for _, request := range before {
				turn(g.t, conn, request)
			}
			frame := turn(g.t, conn, websocketTurn)
			if frame.Get("type").String() != "error" || frame.Get("status").Int() != http.StatusTooManyRequests {
				g.t.Errorf("%s: %s", path, frame.Raw)
			}
			g.checkUsedUpOnCodex(names, frame.Get("headers.Retry-After").String(), frame.Get("error"))
		}
	}
}

func onOtherPaths() []pathCall {
	return slices.Concat(messagesCalls, []pathCall{
		{"/v1/chat/completions", `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/chat/completions", `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`},
	})
}

func TestEveryRoutedPathSaysWhenAUsedUpLoginOpens(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, claudeAndCodexRoutes, aLoginIsUsedUp, aLoginIsUsedUp, false)
	g.untilNoLoginIsLeft(pathCall{"/v1/messages", claudeCall}, pathCall{"/v1/responses", codexCall})
	calls := g.fake.claudeCalls.Load()
	g.checkCodexPaths("Claude and Codex", codexCalls[:5])
	g.checkCodexPaths("Codex", codexCalls[5:])
	g.checkCodexWebsockets("Claude and Codex")
	for _, call := range onOtherPaths() {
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
		"used up and no time is known":         {codexOnlyRoute, aLoginServes, aLoginIsUsedUpWithNoTime, false, pathCall{"/v1/responses", codexCall}, startingWith("auth_unavailable: Gateway: every Codex login has used up its limit: ")},
		"no route and no time is known":        {noRoutes, aLoginServes, aLoginIsUsedUpWithNoTime, false, pathCall{"/v1/responses", codexCall}, startingWith(coolingDown)},
		"one provider on the route is refused": {codexOnlyRoute, aLoginServes, aLoginIsSignedOut, false, pathCall{"/v1/responses", codexCall}, exactly(codex)},
		"some of each and only Codex opens":    {claudeAndCodexRoutes, aLoginIsSignedOut, aLoginIsUsedUp, false, pathCall{"/v1/responses", codexCall}, usedUpCodex},
		"a switched-off login is left out":     {claudeAndCodexRoutes, aLoginServes, aLoginIsUsedUp, true, pathCall{"/v1/responses", codexCall}, usedUpCodex},
		"no route is refused":                  {noRoutes, aLoginIsSignedOut, aLoginServes, false, pathCall{"/v1/messages", claudeCall}, startingWith(claude)},
		"a short cooldown for an error":        {codexOnlyRoute, aLoginServes, aLoginFails, false, pathCall{"/v1/responses", codexCall}, startingWith(noLoginAndNoReason)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startNoLoginGateway(t, state.routing, state.claudeSays, state.codexSays, state.claudeIsOff)
			body := g.untilNoLoginIsLeft(state.call)
			if message := body.Get("error.message").String(); !state.says(g)(message) {
				t.Error(body.Raw)
			}
		})
	}
}

func usedUpCodex(g noLoginGateway) func(string) bool {
	return startingWith("Gateway: every Codex login has used up its limit. Opens " + g.fake.opensAt.UTC().Format("2006-01-02 15:04Z") + ". (reset after ")(g)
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
	for _, call := range onOtherPaths() {
		_, _, _ = g.answer(call.path, "client-agent", call.body)
		status, header, body := g.answer(call.path, "client-agent", call.body)
		if message := body.Get("error.message").String(); status != http.StatusTooManyRequests || header.Get("Retry-After") == "" || !strings.HasPrefix(message, coolingDown) || strings.Contains(message, "Gateway:") {
			t.Errorf("%s: %d %v %s", call.path, status, header, body.Raw)
		}
	}
	g.checkCodexPaths("Codex", codexCalls)
	g.checkCodexWebsockets("Codex")
}

func TestARouteGoesOnFromAUsedUpLogin(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsUsedUp)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.edit(t, noRoutes, claudeAndCodexRoutes)
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	g := files.startServing(t, "house-model", "claude-opus-5-5", "gpt-6.2-sol")
	for range 2 {
		for _, call := range codexCalls[:5] {
			if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK {
				t.Errorf("%s: %d %s", call.path, status, body)
			}
		}
		for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
			if last := turn(t, g.websocket(path, "client-agent"), websocketTurn); last.Get("type").String() != "response.completed" {
				t.Errorf("%s: %s", path, last.Raw)
			}
		}
	}
}
