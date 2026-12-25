package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

const (
	mayHaveChildren   = ", may-have-children: true"
	aCallCostsADollar = `  prices:
    claude-opus-5-5: {input: 1000, output: 0, cache-read: 0}
    gpt-6.2-sol: {input: 500, output: 0, cache-read: 0}
    house-model: {input: 2000, output: 0, cache-read: 0}
`
)

func (g *gateway) keyOfChild(id, capUSD string) string {
	g.t.Helper()
	g.putChild(id, childTerms{cap: capUSD})
	return childKeyOf(id)
}

func (g *gateway) allEvents() string {
	_, body := g.call(http.MethodGet, "/v1/budgets/events?limit=500", "client-manager", "", nil)
	return ojson.Parse(body).Get("events").Raw
}

func checkChildIsSpent(t *testing.T, refusal ojson.Result, errorType, retryAfter string) {
	t.Helper()
	if seconds, err := strconv.Atoi(retryAfter); err != nil || seconds < 61 {
		t.Errorf("Retry-After: %q", retryAfter)
	}
	if refusal.Get("type").String() != errorType || refusal.Get("code").String() != "child_key_spent" || !strings.HasPrefix(refusal.Get("message").String(), "Thread budget: ") {
		t.Errorf("the refusal: %s", refusal.Raw)
	}
}

func (g *gateway) childIsSpent(key string) {
	g.t.Helper()
	status, header, body := g.answer("/v1/messages", key, claudeCall)
	if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" {
		g.t.Fatalf("%d %v %s\n%s", status, header, body.Raw, g.log)
	}
	checkChildIsSpent(g.t, body.Get("error"), rateLimitError, header.Get("Retry-After"))
}

func dollarGateway(t *testing.T, edits ...string) (g *gateway, files gatewayFiles, upstream string, attempts func() int64) {
	t.Helper()
	upstream, tried := fakeUpstream(t)
	files = gatewayIn(t, upstream, "")
	files.write(t, upstream, files.blockWithChildren()+aCallCostsADollar)
	for i := 0; i < len(edits); i += 2 {
		files.edit(t, edits[i], strings.ReplaceAll(edits[i+1], "UPSTREAM", upstream))
	}
	return files.start(t), files, upstream, tried.Load
}

func TestASpentChildIsRefusedOnEveryPathAndItsParentNeverNotices(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t, "  openai-compatibility:\n", "  meta: [{name: muse-made-up, base-url: UPSTREAM, keys: [{api-key: upstream-muse}]}]\n  xai: [{name: xai-made-up, base-url: UPSTREAM, keys: [{api-key: upstream-xai}]}]\n  openai-compatibility:\n")
	key := g.keyOfChild("child-1", "1")
	g.mustCall("/v1/messages", key, claudeCall, nil)
	g.childIsSpent(key)
	before, tried, events := g.used("agent"), attempts(), g.allEvents()
	refusedCalls := int64(1)
	for _, group := range []struct {
		calls               []pathCall
		envelope, errorType string
	}{{messagesCalls, "error", rateLimitError}, {codexCalls, "", usageLimitReached}, {otherCalls, "", rateLimitError}} {
		for _, call := range group.calls {
			t.Run(call.path, func(t *testing.T) {
				status, header, body := g.answer(call.path, key, call.body)
				if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" || !strings.HasPrefix(header.Get("Content-Type"), "application/json") || body.Get("type").String() != group.envelope {
					t.Errorf("%d %v %s", status, header, body.Raw)
				}
				checkChildIsSpent(t, body.Get("error"), group.errorType, header.Get("Retry-After"))
			})
			refusedCalls++
		}
	}
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		frame := turn(t, g.websocket(path, key), websocketTurn)
		if frame.Get("type").String() != "error" || frame.Get("status").Int() != http.StatusTooManyRequests {
			t.Errorf("%s: %s", path, frame.Raw)
		}
		checkChildIsSpent(t, frame.Get("error"), usageLimitReached, frame.Get("headers.Retry-After").String())
		refusedCalls++
	}
	if status, body := g.call(http.MethodPost, "/v1/messages", key, claudeStreamCall, map[string]string{"X-Claude-Code-Agent-Id": "a1"}); status != http.StatusTooManyRequests || !strings.Contains(body, "child_key_spent") {
		t.Errorf("a subagent's call: %d %s", status, body)
	}
	refusedCalls++
	for _, call := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/images/generations", `{"model":"gpt-image-1.5","prompt":"hi"}`},
		{http.MethodPost, "/v1/images/edits", `{"prompt":"hi","images":[{"image_url":"data:image/png;base64,AA=="}]}`},
		{http.MethodPost, "/openai/v1/videos", `{"model":"sora-2","prompt":"hi"}`},
		{http.MethodPost, "/v1/videos/generations", `{"model":"xai/grok-imagine-video","prompt":"hi"}`},
		{http.MethodPost, "/v1/audio/speech", `{"model":"tts-1","input":"hi"}`},
		{http.MethodPost, "/v1/tts", `{"input":"hi"}`},
		{http.MethodPost, "/v1/realtime/calls", `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-realtime"}}`},
		{http.MethodGet, "/v1/videos/made-up", ""},
	} {
		if status, body := g.call(call.method, call.path, key, call.body, nil); status != http.StatusTooManyRequests || !strings.Contains(body, "child_key_spent") {
			t.Errorf("%s: %d %s", call.path, status, body)
		}
		refusedCalls++
	}
	if _, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/realtime?model=gpt-realtime", http.Header{"Authorization": {"Bearer " + key}}); err == nil || response == nil || response.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a realtime connection: %v %+v", err, response)
	}
	refusedCalls++

	if now := attempts(); now != tried {
		t.Errorf("%d refused calls went upstream", now-tried)
	}
	if after := g.used("agent"); after.Raw != before.Raw || after.Get("today.usd").Float() != 1 || after.Get("last_refused").Raw != "[]" {
		t.Errorf("the parent noticed:\n%s\n%s", before.Raw, after.Raw)
	}
	if swarm := g.used("swarm"); swarm.Get("last_refused").Raw != "[]" || strings.Contains(swarm.Raw, "child_key_spent") {
		t.Errorf("the parent's subagents noticed: %s", swarm.Raw)
	}
	if now := g.allEvents(); now != events {
		t.Errorf("events:\n%s\n%s", events, now)
	}
	if child := g.child("child-1"); child.Get("refused").Int() != refusedCalls || child.Get("used_usd").Float() != 1 {
		t.Errorf("want %d refusals: %s", refusedCalls, child.Raw)
	}
	if status, body := g.call(http.MethodGet, "/v1/budgets", key, "", nil); status != http.StatusForbidden || ojson.Get(body, "error.code").String() != "child_key_not_allowed" {
		t.Errorf("the child read the budgets: %d %s", status, body)
	}
	g.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	if strings.Contains(g.log.String(), key) {
		t.Error("the child key is in the log")
	}
}

func (g *gateway) errorLogs() (names []string) {
	g.t.Helper()
	logs, err := filepath.Glob(filepath.Join(g.process.Dir, "auths", "logs", "error-*.log"))
	if err != nil {
		g.t.Fatal(err)
	}
	for _, log := range logs {
		names = append(names, filepath.Base(log))
	}
	return names
}

func TestARefusedChildKeyWritesNoErrorLog(t *testing.T) {
	t.Parallel()
	g, _, _, _ := dollarGateway(t, "  openai-compatibility:\n", "  meta: [{name: muse-made-up, base-url: UPSTREAM, keys: [{api-key: upstream-muse}]}]\n  openai-compatibility:\n")
	g.putChild("ended", childTerms{ended: true})
	spent := g.keyOfChild("spent", "1")
	socket := g.websocket("/v1/responses", spent)
	if served := turn(t, socket, websocketTurn); served.Get("type").String() != "response.completed" {
		t.Fatal(served.Raw)
	}
	if refused := turn(t, socket, websocketTurn); refused.Get("error.code").String() != "child_key_spent" {
		t.Fatal(refused.Raw)
	}
	_ = socket.Close()
	for code, key := range map[string]string{"child_key_unknown": childKeyOf("never put"), "child_key_ended": childKeyOf("ended"), "child_key_spent": spent} {
		for _, call := range slices.Concat(messagesCalls, codexCalls, otherCalls) {
			if _, _, body := g.answer(call.path, key, call.body); body.Get("error.code").String() != code {
				t.Errorf("%s: %s, want %s", call.path, body.Raw, code)
			}
		}
	}
	if _, _, body := g.answer("/v1/realtime/client_secrets", spent, `{}`); body.Get("error.code").String() != "child_key_not_allowed" {
		t.Errorf("a client secret: %s", body.Raw)
	}
	if status, _, body := g.answer("/v1/messages", g.keyOfChild("free", "null"), `{"model":"no-such-model","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`); status < http.StatusBadRequest {
		t.Fatalf("a model nobody has: %d %s", status, body.Raw)
	}
	eventually(t, "the real error is logged", func() bool { return len(g.errorLogs()) > 0 })
	if logs := g.errorLogs(); len(logs) != 1 || !strings.Contains(logs[0], "v1-messages") {
		t.Errorf("want only the log of the real error: %d logs %q", len(logs), logs)
	}
}

func TestAChildsCapIsMovedAtAnyTime(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t)
	key := g.keyOfChild("child-1", "0")
	g.childIsSpent(key)
	g.putChild("child-1", childTerms{cap: "0.5"})
	g.mustCall("/v1/messages", key, claudeCall, nil)
	g.childIsSpent(key)
	g.putChild("child-1", childTerms{cap: "1.5"})
	g.mustCall("/v1/responses", key, codexCall, nil)
	g.childIsSpent(key)
	g.putChild("child-1", childTerms{})
	g.mustCall("/v1/chat/completions", key, houseCall, nil)
	g.putChild("child-1", childTerms{cap: "1"})
	g.childIsSpent(key)
	eventually(t, "both are charged", func() bool {
		return g.child("child-1").Get("used_usd").Float() == 3 && g.used("agent").Get("today.usd").Float() == 3
	}, func() string { return g.child("child-1").Raw + g.used("agent").Raw })
	if tried := attempts(); tried != 4 {
		t.Errorf("%d attempts upstream, want the three calls and the first one's try on the limited key", tried)
	}
}

func TestTheCallRightAfterTheOnePastTheCapIsRefused(t *testing.T) {
	t.Parallel()
	g, _, _, _ := dollarGateway(t)
	for child := range 25 {
		id := fmt.Sprint("child-", child)
		key := g.keyOfChild(id, "0.5")
		call := []pathCall{messagesCalls[0], messagesCalls[1], codexCalls[0], codexCalls[1]}[child%4]
		g.mustCall(call.path, key, call.body, nil)
		if status, body := g.call(http.MethodPost, "/v1/messages", key, claudeCall, nil); status != http.StatusTooManyRequests {
			t.Errorf("%s: %d %s", id, status, body)
		}
	}
}

func TestOfTenCallsAtOnceOnlyAsManyRunAsTheCapHasRoomFor(t *testing.T) {
	t.Parallel()
	g, _, _, _ := dollarGateway(t)
	for range 3 {
		g.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	}
	eventually(t, "what a call costs is known", func() bool { return g.used("agent").Get("today.usd").Float() == 3 })
	for _, room := range []int{1, 3} {
		id := fmt.Sprint("child-", room)
		key := g.keyOfChild(id, fmt.Sprint(room))
		var calls sync.WaitGroup
		var mu sync.Mutex
		var running []io.Closer
		refused := 0
		for range 10 {
			calls.Go(func() {
				request, _ := http.NewRequest(http.MethodPost, "http://"+g.address+"/v1/messages", strings.NewReader(strings.Replace(claudeStreamCall, `"hi"`, `"`+stalls+`"`, 1)))
				request.Header.Set("Authorization", "Bearer "+key)
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if response.StatusCode == http.StatusOK {
					running = append(running, response.Body)
					return
				}
				refused++
				content, _ := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if !strings.Contains(string(content), "child_key_spent") || !strings.Contains(string(content), "running calls") {
					t.Errorf("%d %s", response.StatusCode, content)
				}
			})
		}
		calls.Wait()
		if len(running) != room || refused != 10-room {
			t.Errorf("room for %d: %d calls run and %d are refused", room, len(running), refused)
		}
		for _, call := range running {
			_ = call.Close()
		}
		eventually(t, "the calls that ended make room or are charged", func() bool {
			used := g.child(id).Get("used_usd").Float()
			status, _ := g.call(http.MethodPost, "/v1/messages", key, claudeCall, nil)
			return used >= float64(room) && status == http.StatusTooManyRequests || used < float64(room) && status == http.StatusOK
		}, func() string { return g.child(id).Raw })
	}
}

func TestAnOpenWebsocketsNextTurnPastTheCapIsRefused(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t)
	for i, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		id := fmt.Sprint("child-", i)
		key, before := g.keyOfChild(id, "1"), attempts()
		conn := g.websocket(path, key)
		if served := turn(t, conn, websocketTurn); served.Get("type").String() != "response.completed" {
			t.Fatalf("%s: %s", path, served.Raw)
		}
		frame := turn(t, conn, websocketTurn)
		if frame.Get("status").Int() != http.StatusTooManyRequests {
			t.Errorf("%s, a turn past the cap: %s", path, frame.Raw)
		}
		checkChildIsSpent(t, frame.Get("error"), usageLimitReached, frame.Get("headers.Retry-After").String())
		if tried := attempts() - before; tried != 1 {
			t.Errorf("%s: %d turns went upstream", path, tried)
		}

		g.putChild(id, childTerms{cap: "9"})
		conn = g.websocket(path, key)
		if served := turn(t, conn, websocketTurn); served.Get("type").String() != "response.completed" {
			t.Errorf("%s, with a raised cap: %s", path, served.Raw)
		}
		g.putChild(id, childTerms{cap: "9", ended: true})
		if refused := turn(t, conn, websocketTurn); refused.Get("status").Int() != http.StatusUnauthorized || refused.Get("error.code").String() != "child_key_ended" {
			t.Errorf("%s, a turn of an ended key: %s", path, refused.Raw)
		}
	}
	if parent := g.used("agent"); parent.Get("last_refused").Raw != "[]" || parent.Get("today.usd").Float() != 4 {
		t.Errorf("the parent: %s", parent.Raw)
	}
}

func TestAnEndedAndAnUnknownChildKeyAreToldApart(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t)
	g.putChild("ended", childTerms{ended: true})
	g.putChild("expired", childTerms{expires: -time.Minute})
	for id, code := range map[string]string{"ended": "child_key_ended", "expired": "child_key_ended", "never put": "child_key_unknown"} {
		for _, call := range slices.Concat(messagesCalls, codexCalls, otherCalls) {
			status, _, body := g.answer(call.path, childKeyOf(id), call.body)
			if status != http.StatusUnauthorized || body.Get("error.code").String() != code || body.Get("error.message").String() == "" || body.Get("error.type").String() == "" {
				t.Errorf("%s, %s: %d %s", id, call.path, status, body.Raw)
			}
		}
		_, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/responses", http.Header{"Authorization": {"Bearer " + childKeyOf(id)}})
		if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s, a websocket: %v %+v", id, err, response)
		}
	}
	if tried := attempts(); tried != 0 {
		t.Errorf("%d refused calls went upstream", tried)
	}
	g.putChild("ended", childTerms{})
	g.mustCall("/v1/messages", childKeyOf("ended"), claudeCall, nil)
}

func TestASpentChildGetsNoOtherModelOfARoute(t *testing.T) {
	t.Parallel()
	upstream, attempts := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsUsedUp)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.write(t, upstream, files.blockWithChildren()+aCallCostsADollar)
	files.edit(t, noRoutes, claudeAndCodexRoutes)
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	g := files.startServing(t, "house-model", "claude-opus-5-5", "gpt-6.2-sol")
	key := g.keyOfChild("child-1", "1")
	g.mustCall("/v1/responses", key, codexCall, nil)
	if child := g.child("child-1"); child.Get("used_usd").Float() != 1 || child.Get("refused").Int() != 0 {
		t.Errorf("a call served by the fallback: %s", child.Raw)
	}
	before := attempts.Load()
	for _, call := range codexCalls[:5] {
		status, header, body := g.answer(call.path, key, call.body)
		if status != http.StatusTooManyRequests {
			t.Errorf("%s: %d %s", call.path, status, body.Raw)
		}
		checkChildIsSpent(t, body.Get("error"), usageLimitReached, header.Get("Retry-After"))
	}
	frame := turn(t, g.websocket("/v1/responses", key), websocketTurn)
	checkChildIsSpent(t, frame.Get("error"), usageLimitReached, frame.Get("headers.Retry-After").String())
	g.childIsSpent(key)
	if tried := attempts.Load() - before; tried != 0 {
		t.Errorf("%d refused calls went to a fallback", tried)
	}
	g.mustCall("/v1/responses", "client-agent", codexCall, nil)
}

func TestASpentChildIsRefusedWhateverItsParentMayDo(t *testing.T) {
	t.Parallel()
	e := startEnforcedGateway(t, "on", "limited"+mayHaveChildren, percentUsedWithAFullPot)
	key := e.keyOfChild("child-1", fmt.Sprint(enforcedUSDPerCall))
	e.mustCall("/v1/messages", key, claudeCall, nil)
	eventually(t, "the parent is charged", func() bool { return e.used("agent").Get("today.usd").Float() == enforcedUSDPerCall })
	neverNotices := func(when string) {
		t.Helper()
		parent, events, calls := e.used("agent"), e.allEvents(), e.fake.claudeCalls.Load()
		for range 5 {
			e.childIsSpent(key)
		}
		if now := e.used("agent"); now.Get("refused").Raw != parent.Get("refused").Raw || now.Get("last_refused").Raw != parent.Get("last_refused").Raw || now.Get("today").Raw != parent.Get("today").Raw {
			t.Errorf("%s, the parent noticed:\n%s\n%s", when, parent.Raw, now.Raw)
		}
		if now := e.allEvents(); now != events {
			t.Errorf("%s, events:\n%s\n%s", when, events, now)
		}
		if now := e.fake.claudeCalls.Load(); now != calls {
			t.Errorf("%s, %d refused calls went upstream", when, now-calls)
		}
	}
	neverNotices("limited, with a full pot")
	changed := func(fields string) {
		t.Helper()
		before := e.allEvents()
		e.mustChange(fields)
		eventually(t, "the change is told", func() bool { return e.allEvents() != before })
	}
	changed(`"id":"off-1","op":"limits","state":"off","minutes":60`)
	neverNotices("while limits are switched off")
	changed(`"id":"on-1","op":"limits","state":"on"`)
	e.emptyThePot()
	neverNotices("limited, with an empty pot")
	unspent := e.keyOfChild("child-2", "null")
	status, _, body := e.answer("/v1/messages", unspent, claudeCall)
	if status != http.StatusTooManyRequests || body.Get("error.code").String() != "gateway_key_budget" || body.Get("error.key").String() != "agent" {
		t.Errorf("a child with room on its parent's empty pot: %d %s", status, body.Raw)
	}
	if child := e.child("child-2"); child.Get("refused").Int() != 0 {
		t.Errorf("its parent's refusal is counted as the child's: %s", child.Raw)
	}
	for _, mode := range []string{"free", "spare"} {
		e.configure(t, "on", mode+mayHaveChildren)
		eventually(t, "the parent is "+mode, func() bool { return e.used("agent").Get("mode").String() == mode }, func() string { return e.used("agent").Raw })
		neverNotices(mode)
	}
	e.checkLog()
}

func TestASpentChildOfANitroKeyRedeemsNothing(t *testing.T) {
	t.Parallel()
	n := startNitroGateway(t, "on", 95)
	n.files.edit(t, "{name: agent, mode: limited}", "{name: agent, mode: limited"+mayHaveChildren+"}")
	eventually(t, "the key may have children", func() bool {
		status, _ := n.putChildAs("client-agent", "child-1", childKeyOf("child-1"), childTerms{cap: "0"})
		return status == http.StatusOK
	}, n.log.String)
	n.mustChange(nitroForAnHour)
	const refusals, enoughForALookAndItsRequest = 30, 100 * time.Millisecond
	for range refusals {
		n.childIsSpent(childKeyOf("child-1"))
		time.Sleep(enoughForALookAndItsRequest)
	}
	n.hasRedeemed("while only a spent child is refused", 0)
	if told := n.used("agent").Get("last_refused").Raw; told != "[]" {
		t.Errorf("last_refused: %s", told)
	}
	n.untilARefusalRedeems(1)
}
