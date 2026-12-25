package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAUsedUpLoginIsAnsweredWith429OnlyOnCodexPathsAndOnlyWithTheProvidersTime(t *testing.T) {
	const model = codexModel
	type refusal struct {
		opens     time.Duration
		namesIt   bool
		withoutIt bool
		failures  int
	}
	noTime, noTimeAfterFailures := refusal{withoutIt: true}, refusal{withoutIt: true, failures: 10}
	in := func(wait time.Duration) refusal { return refusal{opens: wait} }
	named := func(wait time.Duration) refusal { return refusal{opens: wait, namesIt: true} }
	type login []refusal
	for name, state := range map[string]struct {
		path      string
		logins    []login
		seconds   int64
		staysAsIs bool
	}{
		"in five hours":                     {path: "/v1/responses", logins: []login{{in(5 * time.Hour)}}, seconds: 5 * 60 * 60},
		"in ten seconds":                    {path: "/v1/responses/compact", logins: []login{{in(10 * time.Second)}}, seconds: 61},
		"a path of Codex behind its prefix": {path: "/backend-api/codex/responses", logins: []login{{in(5 * time.Hour)}}, seconds: 5 * 60 * 60},
		"a messages call":                   {path: "/v1/messages", logins: []login{{in(5 * time.Hour)}}, staysAsIs: true},
		"a chat completions call":           {path: "/v1/chat/completions", logins: []login{{in(5 * time.Hour)}}, staysAsIs: true},
		"no time":                           {path: "/v1/responses", logins: []login{{noTime}}, staysAsIs: true},
		"no time at first and then a week":  {path: "/v1/responses", logins: []login{{noTime, in(7 * 24 * time.Hour)}}, seconds: 7 * 24 * 60 * 60},
		"no time at first and then twenty minutes in the provider's words": {path: "/v1/responses", logins: []login{{noTime, named(20 * time.Minute)}}, seconds: 20 * 60},
		"the first of two to open":              {path: "/v1/responses", logins: []login{{in(5 * time.Hour)}, {in(2 * time.Hour)}}, seconds: 2 * 60 * 60},
		"the first of two to open has no time":  {path: "/v1/responses", logins: []login{{in(5 * time.Hour)}, {noTime}}, staysAsIs: true},
		"the second of two to open has no time": {path: "/v1/responses", logins: []login{{noTimeAfterFailures}, {in(5 * time.Minute)}}, seconds: 5 * 60},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, model)
			for i, login := range state.logins {
				id := strings.ReplaceAll(t.Name(), "/", "-") + string(rune('a'+i))
				test.loginAs(id, "codex", func(auth *Auth) {
					auth.ModelStates = map[string]*ModelState{model: {Status: StatusActive, Quota: QuotaState{BackoffLevel: login[0].failures}}}
				})
				for _, refused := range login {
					says := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: `{"error":{"type":"usage_limit_reached"}}`}
					if refused.namesIt {
						says.Message = fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_in_seconds":%d}}`, int64(refused.opens.Seconds()))
					}
					result := Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: &refused.opens, Error: says}
					if refused.withoutIt {
						result.RetryAfter = nil
					}
					test.manager.MarkResult(context.Background(), result)
				}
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

func TestAUsedUpLoginIsNotTheReasonWhileAnotherIsAboutToListTheModel(t *testing.T) {
	r := newModelRouteTest(t, codexModel)
	r.loginAs("used-up", "codex", nil)
	r.loginAs("just-added", "codex", nil)
	registry.GetGlobalRegistry().UnregisterClient("just-added")
	fiveDays := 5 * 24 * time.Hour
	r.manager.MarkResult(context.Background(), Result{
		AuthID: "used-up", Provider: "codex", Model: codexModel, RetryAfter: &fiveDays,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"},
	})
	execute := func() error {
		_, err := r.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: codexModel}, cliproxyexecutor.Options{})
		return err
	}
	if err := execute(); err == nil || strings.Contains(err.Error(), "Gateway:") {
		t.Errorf("%v", err)
	} else if frame, refused := GatewayRefusalFrame(err); refused {
		t.Errorf("%s", frame)
	}
	registry.GetGlobalRegistry().UnregisterClient("used-up")
	r.manager.mu.Lock()
	r.manager.auths["just-added"].Disabled = true
	r.manager.mu.Unlock()
	if frame, refused := GatewayRefusalFrame(execute()); !refused {
		t.Errorf("its own models aren't listed yet either: %s", frame)
	}
}
