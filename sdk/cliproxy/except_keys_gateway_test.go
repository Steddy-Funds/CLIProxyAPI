package cliproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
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

func codexOverWebsocket(t *testing.T) (url string, turns *atomic.Int64) {
	t.Helper()
	turns = &atomic.Int64{}
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			turns.Add(1)
			for line := range strings.Lines(codexStream) {
				if event, ok := strings.CutPrefix(line, "data: "); ok {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(strings.TrimSpace(event)))
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, turns
}

func TestATurnOfAnExceptKeyLeavesTheLoginOfAFallback(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	overWebsocket, turns := codexOverWebsocket(t)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), strings.NewReplacer("UPSTREAM", overWebsocket, "upstream-codex", "upstream-codex, websockets: true").Replace(codexKeysPart))
	files.edit(t, noRoutes, "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, providers: [claude], "+notForLongOrSwarm+"fallbacks: [{model: gpt-6.2-sol, providers: [codex]}]}]}\n"+noRoutes)
	g := files.startServing(t, "house-model", "gpt-6.2-sol")
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		conn := g.websocket(path, "client-agent")
		before := turns.Load()
		for range 2 {
			if last := turn(t, conn, websocketTurn); last.Get("type").String() != "response.completed" {
				t.Fatalf("%s: %s", path, last.Raw)
			}
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(spawnedTurn)); err != nil {
			t.Fatal(err)
		}
		if _, frame, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
			t.Errorf("%s: %v %s", path, err, frame)
		}
		if status, body := g.call(http.MethodPost, path, "client-long", spawnedTurn, nil); status != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s", path, status, body)
		}
		if served := turns.Load() - before; served != 2 {
			t.Errorf("%s: %d turns over the upstream's websocket", path, served)
		}
	}
}
