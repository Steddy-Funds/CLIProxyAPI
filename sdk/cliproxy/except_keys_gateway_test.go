package cliproxy

import (
	"net/http"
	"strings"
	"testing"
)

const (
	notForLongOrSwarm = "except-keys: [long, swarm], "
	spawnedTurn       = `{"type":"response.create","model":"gpt-6.2-sol","client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
)

func routesExceptForSome() string {
	return strings.ReplaceAll(claudeAndCodexRoutes, "fallbacks: ", notForLongOrSwarm+"fallbacks: ")
}

func TestAUsedUpLoginEndsTheRouteForItsExceptKeys(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsUsedUp)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.write(t, upstream, files.block())
	files.edit(t, noRoutes, routesExceptForSome())
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	g := noLoginGateway{files.startServing(t, "house-model", "claude-opus-5-5", "gpt-6.2-sol"), fake}
	for _, call := range codexCalls[:5] {
		if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK {
			t.Errorf("%s: %d %s", call.path, status, body)
		}
		status, header, body := g.answer(call.path, "client-long", call.body)
		if status != http.StatusTooManyRequests {
			t.Errorf("%s: %d %s", call.path, status, body.Raw)
		}
		g.checkUsedUpOnCodex("Codex", header.Get("Retry-After"), body.Get("error"))
	}
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		conn := g.websocket(path, "client-agent")
		if last := turn(t, conn, websocketTurn); last.Get("type").String() != "response.completed" {
			t.Errorf("%s: %s", path, last.Raw)
		}
		refused := turn(t, conn, spawnedTurn)
		g.checkUsedUpOnCodex("Codex", refused.Get("headers.Retry-After").String(), refused.Get("error"))
	}
}

func TestSwitchedOffLoginsEndTheRouteForItsExceptKeys(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	files := routedGateway(t, upstream, true, "claude")
	files.edit(t, claudeAndCodexRoutes, routesExceptForSome())
	g := files.startServing(t, "house-model", "gpt-6.2-sol")
	const claudeIsOff = "Gateway: every Claude login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."
	asSubagent := map[string]string{"X-Claude-Code-Agent-Id": "a1"}
	for _, call := range routedClaudeCalls {
		if status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil); status != http.StatusOK {
			t.Errorf("%s: %d %s", call.path, status, body)
		}
		want := http.StatusServiceUnavailable
		if strings.HasPrefix(call.path, "/v1/messages") {
			want = http.StatusForbidden
		}
		for key, header := range map[string]map[string]string{"client-long": nil, "client-agent": asSubagent} {
			if status, body := g.call(http.MethodPost, call.path, key, call.body, header); status != want || !strings.Contains(body, claudeIsOff) {
				t.Errorf("%s of %s: %d %s", call.path, key, status, body)
			}
		}
	}
	for _, call := range routedCodexCalls {
		if status, body := g.call(http.MethodPost, call.path, "client-long", call.body, nil); status != http.StatusOK {
			t.Errorf("%s: %d %s", call.path, status, body)
		}
	}
}
