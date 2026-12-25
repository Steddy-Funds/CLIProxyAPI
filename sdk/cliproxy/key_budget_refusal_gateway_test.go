package cliproxy

import (
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

func (f gatewayFiles) edit(t *testing.T, old, new string) {
	t.Helper()
	content, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), old) {
		t.Fatalf("the configuration has no %q", old)
	}
	if err = os.WriteFile(f.config, []byte(strings.Replace(string(content), old, new, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (g *gateway) answer(path, key, body string) (int, http.Header, ojson.Result) {
	g.t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+g.address+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		g.t.Fatal(err)
	}
	if !ojson.ValidBytes(content) {
		g.t.Errorf("%s: not one JSON object: %d %s", path, response.StatusCode, content)
	}
	return response.StatusCode, response.Header, ojson.ParseBytes(content)
}

func (g *gateway) websocket(path, key string) *websocket.Conn {
	g.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+path, http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		g.t.Fatalf("the upgrade on %s: %v %+v", path, err, response)
	}
	g.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func turn(t *testing.T, conn *websocket.Conn, request string) (last ojson.Result) {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("after %s: %v", request, err)
		}
		last = ojson.ParseBytes(frame)
		if slices.Contains([]string{"error", "response.failed", "response.completed"}, last.Get("type").String()) {
			return last
		}
	}
}

const (
	websocketTurn    = `{"type":"response.create","model":"gpt-6.2-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	websocketPrewarm = `{"type":"response.create","model":"gpt-6.2-sol","generate":false,"input":[]}`

	rateLimitError    = "rate_limit_error"
	usageLimitReached = "usage_limit_reached"
)

type pathCall struct{ path, body string }

var (
	messagesCalls = []pathCall{{"/v1/messages", claudeCall}, {"/v1/messages", claudeStreamCall}, {"/v1/messages?beta=true", claudeStreamCall}}
	codexCalls    = []pathCall{
		{"/v1/responses", codexCall},
		{"/v1/responses", strings.Replace(codexCall, `"stream":true,`, "", 1)},
		{"/v1/responses/compact", strings.Replace(codexCall, `"stream":true,`, "", 1)},
		{"/backend-api/codex/responses", codexCall},
		{"/backend-api/codex/responses/compact", strings.Replace(codexCall, `"stream":true,`, "", 1)},
		{"/backend-api/codex/alpha/search", `{"id":"s1","model":"gpt-6.2-sol","query":"hi"}`},
	}
	otherCalls = []pathCall{
		{"/v1/chat/completions", houseCall},
		{"/v1/chat/completions", strings.Replace(houseCall, `{`, `{"stream":true,`, 1)},
		{"/v1/chat/completions", `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/completions", `{"model":"house-model","prompt":"hi"}`},
		{"/v1/live", `{"sdp":"v=0","session":{"type":"realtime","model":"gpt-realtime"}}`},
		{"/muse-code/search", `{"query":"hi"}`},
		{"/v1/alpha/search", `{"id":"s1","model":"gpt-6.2-sol","query":"hi"}`},
		{"/v1beta/models/claude-opus-5-5:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{"/v1beta/models/claude-opus-5-5:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	}
)

var resetPart = regexp.MustCompile(`\(reset after ([0-9hms]+)\)$`)

func checkRefusal(t *testing.T, refusal ojson.Result, errorType, retryAfter string) {
	t.Helper()
	seconds, err := strconv.ParseInt(retryAfter, 10, 64)
	if err != nil || seconds < 61 {
		t.Errorf("Retry-After: %q", retryAfter)
	}
	for field, want := range map[string]string{"type": errorType, "code": "gateway_key_budget", "key": "agent", "reason": "spare"} {
		if got := refusal.Get(field).String(); got != want {
			t.Errorf("%s: %q, want %q: %s", field, got, want, refusal.Raw)
		}
	}
	message := refusal.Get("message").String()
	reset := resetPart.FindStringSubmatch(message)
	if !strings.HasPrefix(message, "Gateway budget: ") || reset == nil {
		t.Fatalf("message: %q", message)
	}
	if wait, errWait := time.ParseDuration(reset[1]); errWait != nil || int64(wait/time.Second) != seconds {
		t.Errorf("the message says %s, Retry-After %s", reset[1], retryAfter)
	}
	opens, err := time.Parse(time.RFC3339, refusal.Get("retry_at").String())
	if left := time.Until(opens); err != nil || left > time.Duration(seconds+1)*time.Second || left < time.Duration(seconds-20)*time.Second {
		t.Errorf("retry_at: %s, in %s", refusal.Get("retry_at").Raw, left)
	}
	if errorType != usageLimitReached {
		return
	}
	if got := refusal.Get("resets_in_seconds").Int(); got != seconds {
		t.Errorf("resets_in_seconds: %d, Retry-After %d", got, seconds)
	}
	if got := refusal.Get("resets_at").Int(); got-opens.Unix() > 1 || opens.Unix()-got > 1 {
		t.Errorf("resets_at: %d, retry_at %d", got, opens.Unix())
	}
}

func TestEveryPathGetsItsOwnRefusal(t *testing.T) {
	upstream, attempts := fakeUpstream(t)
	for _, passthrough := range []string{"", "requests: {passthrough-headers: true}\n"} {
		t.Run("passthrough headers "+strconv.FormatBool(passthrough != ""), func(t *testing.T) {
			files := gatewayIn(t, upstream, "")
			block := strings.Replace(files.block(), "{name: agent, mode: free, ", "{name: agent, mode: spare, ", 1)
			files.write(t, upstream, passthrough+block)
			files.edit(t, "  openai-compatibility:\n", "  meta: [{name: muse-made-up, base-url: "+upstream+", keys: [{api-key: upstream-muse}]}]\n  openai-compatibility:\n")
			g := files.start(t)
			before := attempts.Load()
			for _, group := range []struct {
				calls              []pathCall
				envelope, errorTyp string
			}{{messagesCalls, "error", rateLimitError}, {codexCalls, "", usageLimitReached}, {otherCalls, "", rateLimitError}} {
				for _, call := range group.calls {
					t.Run(call.path, func(t *testing.T) {
						status, header, body := g.answer(call.path, "client-agent", call.body)
						if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" || !strings.HasPrefix(header.Get("Content-Type"), "application/json") {
							t.Errorf("%d %v %s", status, header, body.Raw)
						}
						for name := range header {
							if strings.HasPrefix(name, "Anthropic-Ratelimit") {
								t.Errorf("%s would make the client show its own plan's limit", name)
							}
						}
						if body.Get("type").String() != group.envelope {
							t.Errorf("the envelope: %s", body.Raw)
						}
						checkRefusal(t, body.Get("error"), group.errorTyp, header.Get("Retry-After"))
					})
				}
			}
			if tried := attempts.Load() - before; tried != 0 {
				t.Errorf("%d refused calls went upstream", tried)
			}
			refusedCalls := int64(len(messagesCalls) + len(codexCalls) + len(otherCalls))
			eventually(t, "the status counts the refusals", func() bool {
				return strings.Contains(g.used("agent").Get("refused").Raw, strconv.FormatInt(refusedCalls, 10))
			}, func() string { return g.used("agent").Raw })
			g.mustCall("/v1/messages", "client-product", claudeCall, nil)
			for _, secret := range []string{"client-agent", "upstream-good"} {
				if strings.Contains(g.log.String(), secret) {
					t.Errorf("%s is in the log", secret)
				}
			}
		})
	}
}

func TestAWebsocketIsRefusedByAFrameAndTheSessionGoesOnOnceItOpens(t *testing.T) {
	upstream, attempts := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	open := files.block()
	files.write(t, upstream, strings.Replace(open, "{name: agent, mode: free, ", "{name: agent, mode: spare, ", 1))
	g := files.start(t)
	eventually(t, "the file watcher runs", func() bool { return strings.Contains(g.log.String(), "file watcher started") })

	paths := []string{"/v1/responses", "/backend-api/codex/responses"}
	waiting := map[string]*websocket.Conn{}
	for _, path := range paths {
		waiting[path] = g.websocket(path, "client-agent")
		for _, prewarmed := range []bool{true, false} {
			conn := g.websocket(path, "client-agent")
			if prewarmed {
				if answer := turn(t, conn, websocketPrewarm); answer.Get("type").String() != "response.completed" {
					t.Errorf("%s: a prewarm that needs no login: %s", path, answer.Raw)
				}
			}
			frame := turn(t, conn, websocketTurn)
			if frame.Get("type").String() != "error" || frame.Get("status").Int() != http.StatusTooManyRequests {
				t.Fatalf("%s: %s", path, frame.Raw)
			}
			checkRefusal(t, frame.Get("error"), usageLimitReached, frame.Get("headers.Retry-After").String())
		}
	}
	if tried := attempts.Load(); tried != 0 {
		t.Errorf("%d refused turns went upstream", tried)
	}

	files.write(t, upstream, open)
	eventually(t, "the key opens", func() bool { return g.used("agent").Get("mode").String() == "free" }, g.log.String)
	for _, path := range paths {
		for name, conn := range map[string]*websocket.Conn{"open all along": waiting[path], "new": g.websocket(path, "client-agent")} {
			if served := turn(t, conn, websocketTurn); served.Get("type").String() != "response.completed" {
				t.Errorf("%s, a connection %s: %s", path, name, served.Raw)
			}
		}
	}
}
