package cliproxy

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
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
	noCap             = "null"
	mayHaveChildren   = ", may-have-children: true"
	aCallCostsADollar = `  prices:
    claude-opus-5-5: {input: 1000, output: 0, cache-read: 0}
    gpt-6.2-sol: {input: 500, output: 0, cache-read: 0}
    house-model: {input: 2000, output: 0, cache-read: 0}
`
)

func childKey(id string) string {
	return fmt.Sprintf("sk-t3c-%.32x", sha256.Sum256([]byte("made up "+id)))
}

func (g *gateway) tryToPutChild(parent, id, capUSD string, ended bool, expires time.Time) (int, string) {
	g.t.Helper()
	body := fmt.Sprintf(`{"key_sha256":"%x","label":"a made-up thread","cap_usd":%s,"expires_at":%q,"ended":%t}`,
		sha256.Sum256([]byte(childKey(id))), capUSD, expires.UTC().Format(time.RFC3339), ended)
	return g.call(http.MethodPut, "/v1/budgets/keys/"+id, "client-"+parent, body, nil)
}

func (g *gateway) putChild(parent, id, capUSD string) (key string) {
	g.t.Helper()
	if status, body := g.tryToPutChild(parent, id, capUSD, false, time.Now().Add(time.Hour)); status != http.StatusOK {
		g.t.Fatalf("the child key %s: %d %s", id, status, body)
	}
	return childKey(id)
}

func (g *gateway) childOf(parent, id string) ojson.Result {
	_, body := g.call(http.MethodGet, "/v1/budgets/keys", "client-"+parent, "", nil)
	return ojson.Parse(body).Get(`keys.#(id=="` + id + `")`)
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
	block := strings.Replace(files.block(), "{name: agent, mode: free, ", "{name: agent, mode: free"+mayHaveChildren+", ", 1)
	files.write(t, upstream, block+aCallCostsADollar)
	for i := 0; i < len(edits); i += 2 {
		files.edit(t, edits[i], strings.ReplaceAll(edits[i+1], "UPSTREAM", upstream))
	}
	return files.start(t), files, upstream, tried.Load
}

func TestASpentChildIsRefusedOnEveryPathAndItsParentNeverNotices(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t, "  openai-compatibility:\n", "  meta: [{name: muse-made-up, base-url: UPSTREAM, keys: [{api-key: upstream-muse}]}]\n  openai-compatibility:\n")
	key := g.putChild("agent", "child-1", "1")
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
	if child := g.childOf("agent", "child-1"); child.Get("refused").Int() != refusedCalls || child.Get("used_usd").Float() != 1 {
		t.Errorf("want %d refusals: %s", refusedCalls, child.Raw)
	}
	if own, parents := g.status(key).Get("keys.#.key").Raw, g.status("client-agent").Get("keys.#.key").Raw; own != parents || own == "" {
		t.Errorf("the child's view of the budgets: %s, its parent's %s", own, parents)
	}
	g.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	if strings.Contains(g.log.String(), key) {
		t.Error("the child key is in the log")
	}
}

func TestAChildsCapIsMovedAtAnyTime(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t)
	key := g.putChild("agent", "child-1", "0")
	g.childIsSpent(key)
	g.putChild("agent", "child-1", "0.5")
	g.mustCall("/v1/messages", key, claudeCall, nil)
	g.childIsSpent(key)
	g.putChild("agent", "child-1", "1.5")
	g.mustCall("/v1/responses", key, codexCall, nil)
	g.childIsSpent(key)
	g.putChild("agent", "child-1", noCap)
	g.mustCall("/v1/chat/completions", key, houseCall, nil)
	g.putChild("agent", "child-1", "1")
	g.childIsSpent(key)
	eventually(t, "both are charged", func() bool {
		return g.childOf("agent", "child-1").Get("used_usd").Float() == 3 && g.used("agent").Get("today.usd").Float() == 3
	}, func() string { return g.childOf("agent", "child-1").Raw + g.used("agent").Raw })
	if tried := attempts(); tried != 4 {
		t.Errorf("%d attempts upstream, want the three calls and the first one's try on the limited key", tried)
	}
}

func TestTheCallRightAfterTheOnePastTheCapIsRefused(t *testing.T) {
	t.Parallel()
	g, _, _, _ := dollarGateway(t)
	for child := range 25 {
		id := fmt.Sprint("child-", child)
		key := g.putChild("agent", id, "0.5")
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
		key := g.putChild("agent", id, fmt.Sprint(room))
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
			used := g.childOf("agent", id).Get("used_usd").Float()
			status, _ := g.call(http.MethodPost, "/v1/messages", key, claudeCall, nil)
			return used >= float64(room) && status == http.StatusTooManyRequests || used < float64(room) && status == http.StatusOK
		}, func() string { return g.childOf("agent", id).Raw })
	}
}

func TestAnOpenWebsocketsNextTurnPastTheCapIsRefused(t *testing.T) {
	t.Parallel()
	g, _, _, attempts := dollarGateway(t)
	for i, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		id := fmt.Sprint("child-", i)
		key, before := g.putChild("agent", id, "1"), attempts()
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

		g.putChild("agent", id, "9")
		conn = g.websocket(path, key)
		if served := turn(t, conn, websocketTurn); served.Get("type").String() != "response.completed" {
			t.Errorf("%s, with a raised cap: %s", path, served.Raw)
		}
		if status, body := g.tryToPutChild("agent", id, "9", true, time.Now().Add(time.Hour)); status != http.StatusOK {
			t.Fatalf("%d %s", status, body)
		}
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
	inAnHour := time.Now().Add(time.Hour)
	for id, child := range map[string]struct {
		ended   bool
		expires time.Time
	}{"ended": {true, inAnHour}, "expired": {false, time.Now().Add(-time.Minute)}} {
		if status, body := g.tryToPutChild("agent", id, noCap, child.ended, child.expires); status != http.StatusOK {
			t.Fatalf("%s: %d %s", id, status, body)
		}
	}
	for id, code := range map[string]string{"ended": "child_key_ended", "expired": "child_key_ended", "never put": "child_key_unknown"} {
		for _, call := range slices.Concat(messagesCalls, codexCalls, otherCalls) {
			status, _, body := g.answer(call.path, childKey(id), call.body)
			if status != http.StatusUnauthorized || body.Get("error.code").String() != code || body.Get("error.message").String() == "" || body.Get("error.type").String() == "" {
				t.Errorf("%s, %s: %d %s", id, call.path, status, body.Raw)
			}
		}
		_, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/responses", http.Header{"Authorization": {"Bearer " + childKey(id)}})
		if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s, a websocket: %v %+v", id, err, response)
		}
	}
	if tried := attempts(); tried != 0 {
		t.Errorf("%d refused calls went upstream", tried)
	}
	if status, body := g.tryToPutChild("agent", "ended", noCap, false, inAnHour); status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	g.mustCall("/v1/messages", childKey("ended"), claudeCall, nil)
}

func TestASpentChildGetsNoOtherModelOfARoute(t *testing.T) {
	t.Parallel()
	upstream, attempts := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.codexSays.Store(aLoginIsUsedUp)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.write(t, upstream, strings.Replace(files.block(), "{name: agent, mode: free, ", "{name: agent, mode: free"+mayHaveChildren+", ", 1)+aCallCostsADollar)
	files.edit(t, noRoutes, claudeAndCodexRoutes)
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	g := files.startServing(t, "house-model", "claude-opus-5-5", "gpt-6.2-sol")
	key := g.putChild("agent", "child-1", "1")
	g.mustCall("/v1/responses", key, codexCall, nil)
	if child := g.childOf("agent", "child-1"); child.Get("used_usd").Float() != 1 || child.Get("refused").Int() != 0 {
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
	key := e.putChild("agent", "child-1", fmt.Sprint(enforcedUSDPerCall))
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
	e.mustChange(`"id":"off-1","op":"limits","state":"off","minutes":60`)
	neverNotices("while limits are switched off")
	e.mustChange(`"id":"on-1","op":"limits","state":"on"`)
	e.emptyThePot()
	neverNotices("limited, with an empty pot")
	unspent := e.putChild("agent", "child-2", noCap)
	status, _, body := e.answer("/v1/messages", unspent, claudeCall)
	if status != http.StatusTooManyRequests || body.Get("error.code").String() != "gateway_key_budget" || body.Get("error.key").String() != "agent" {
		t.Errorf("a child with room on its parent's empty pot: %d %s", status, body.Raw)
	}
	if child := e.childOf("agent", "child-2"); child.Get("refused").Int() != 0 {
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
		status, _ := n.tryToPutChild("agent", "child-1", "0", false, time.Now().Add(time.Hour))
		return status == http.StatusOK
	}, n.log.String)
	n.mustChange(nitroForAnHour)
	const refusals, enoughForALookAndItsRequest = 30, 100 * time.Millisecond
	for range refusals {
		n.childIsSpent(childKey("child-1"))
		time.Sleep(enoughForALookAndItsRequest)
	}
	n.hasRedeemed("while only a spent child is refused", 0)
	if told := n.used("agent").Get("last_refused").Raw; told != "[]" {
		t.Errorf("last_refused: %s", told)
	}
	n.untilARefusalRedeems(1)
}
