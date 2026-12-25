package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAUsedUpLoginIsAnsweredWith429OnlyOnCodexPathsAndOnlyWithTheProvidersTime(t *testing.T) {
	const model = "gpt-used-up"
	usedUp := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"}
	in := func(wait time.Duration) *time.Duration { return &wait }
	for name, state := range map[string]struct {
		path      string
		opens     []*time.Duration
		seconds   int64
		staysAsIs bool
	}{
		"in five hours":                     {path: "/v1/responses", opens: []*time.Duration{in(5 * time.Hour)}, seconds: 5 * 60 * 60},
		"in ten seconds":                    {path: "/v1/responses/compact", opens: []*time.Duration{in(10 * time.Second)}, seconds: 61},
		"no time":                           {path: "/v1/responses", opens: []*time.Duration{nil}, staysAsIs: true},
		"no time at first and then a week":  {path: "/v1/responses", opens: []*time.Duration{nil, in(7 * 24 * time.Hour)}, seconds: 7 * 24 * 60 * 60},
		"a messages call":                   {path: "/v1/messages", opens: []*time.Duration{in(5 * time.Hour)}, staysAsIs: true},
		"a chat completions call":           {path: "/v1/chat/completions", opens: []*time.Duration{in(5 * time.Hour)}, staysAsIs: true},
		"a path of Codex behind its prefix": {path: "/backend-api/codex/responses", opens: []*time.Duration{in(5 * time.Hour)}, seconds: 5 * 60 * 60},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, model)
			id := strings.ReplaceAll(t.Name(), "/", "-")
			test.add(&Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"email": "one@example.com"}}, model)
			for _, opens := range state.opens {
				test.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: opens, Error: usedUp})
			}
			_, err := test.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			if err == nil || !strings.HasPrefix(err.Error(), "auth_unavailable: Gateway: every Codex login has used up its limit: ") {
				t.Fatalf("%v", err)
			}
			answer, now := httptest.NewRecorder(), time.Now()
			_, written := WriteGatewayRefusal(answer, httptest.NewRequest(http.MethodPost, state.path, nil), err)
			if written == state.staysAsIs {
				t.Fatalf("written %t: %s", written, answer.Body)
			}
			if !written {
				return
			}
			refusal := ojson.GetBytes(answer.Body.Bytes(), "error")
			seconds := refusal.Get("resets_in_seconds").Int()
			if answer.Code != http.StatusTooManyRequests || refusal.Get("type").String() != "usage_limit_reached" ||
				seconds > state.seconds || seconds < state.seconds-5 || refusal.Get("resets_at").Int()-now.Unix()-seconds > 1 {
				t.Errorf("%d %s", answer.Code, answer.Body)
			}
			if frame, refused := GatewayRefusalFrame(err); !refused || ojson.GetBytes(frame, "status").Int() != http.StatusTooManyRequests {
				t.Errorf("%s", frame)
			}
		})
	}
}
