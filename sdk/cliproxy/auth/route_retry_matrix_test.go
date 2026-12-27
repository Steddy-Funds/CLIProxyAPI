package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type routeAnswer struct {
	status                             int
	code, retryAfter, served, attempts string
	wait                               time.Duration
}

type routeScript struct {
	name, first, second, sibling string
	want                         routeAnswer
}

func TestRouteRetryMatrix(t *testing.T) {
	ok := func(served, attempts string, seconds int) routeAnswer {
		return routeAnswer{200, "", "", served, attempts, time.Duration(seconds) * time.Second}
	}
	bad := func(attempts string, seconds int) routeAnswer {
		return routeAnswer{400, "prompt_too_long", "", "", attempts, time.Duration(seconds) * time.Second}
	}
	long := func(attempts string, seconds int) routeAnswer {
		return routeAnswer{429, "slow_down", "60", "", attempts, time.Duration(seconds) * time.Second}
	}
	for _, row := range []routeScript{
		{"open", "ok", "", "", ok("a", "a", 0)},
		{"paused", "paused", "", "", ok("a", "a", 10)},
		{"spent", "spent", "", "", routeAnswer{429, "usage_limit_reached", "3600", "", "", 0}},
		{"withheld", "held", "", "", routeAnswer{429, "gateway_key_budget", "3600", "", "", 0}},
		{"off", "off", "", "", routeAnswer{400, "gateway_logins_off", "", "", "", 0}},
		{"invalid", "400", "", "", bad("a", 0)},
		{"timeout", "408", "", "", ok("a", "aa", 10)},
		{"transport", "transport", "", "", ok("a", "aa", 0)},
		{"short", "429", "", "", ok("a", "aa", 10)},
		{"long", "long", "", "", long("a", 0)},
		{"server_error", "500", "", "", ok("a", "aa", 10)},
		{"paused_bad", "paused/400", "", "", bad("a", 10)},
		{"paused_long", "paused/long", "", "", long("a", 10)},
		{"paused_timeout", "paused/408", "", "", ok("a", "aa", 20)},
		{"paused_transport", "paused/transport", "", "", ok("a", "aa", 10)},
		{"paused_transport_during_cooldown", "paused/busy_transport", "", "", ok("a", "aa", 20)},
		{"open_first", "ok", "ok", "", ok("a", "a", 0)},
		{"first_paused", "paused", "ok", "", ok("b", "b", 0)},
		{"first_spent", "spent", "ok", "", ok("b", "b", 0)},
		{"first_held", "held", "ok", "", ok("b", "b", 0)},
		{"first_off", "off", "ok", "", ok("b", "b", 0)},
		{"second_paused", "long", "paused", "", ok("b", "ab", 10)},
		{"second_spent", "429", "spent", "", ok("a", "aa", 10)},
		{"second_held", "429", "held", "", ok("a", "aa", 10)},
		{"second_off", "429", "off", "", ok("a", "aa", 10)},
		{"both_paused", "paused", "paused", "", ok("a", "a", 10)},
		{"paused_then_long", "paused", "long", "", ok("a", "ba", 10)},
		{"paused_then_bad", "paused", "400", "", bad("b", 0)},
		{"held_then_bad", "paused/400", "held", "", bad("a", 10)},
		{"held_then_long", "paused/long", "held", "", long("a", 10)},
		{"held_then_short", "paused/429", "held", "", ok("a", "aa", 20)},
		{"last_timeout", "spent", "408", "", ok("b", "bb", 10)},
		{"last_transport", "spent", "transport", "", ok("b", "bb", 0)},
		{"last_transport_during_cooldown", "spent", "busy_transport", "", ok("b", "bb", 10)},
		{"last_server_error", "spent", "500", "", ok("b", "bb", 10)},
		{"last_fresh_quota", "spent", "fresh", "", ok("b", "bb", 10)},
		{"short_then_long", "429", "long", "", ok("a", "aba", 10)},
		{"long_then_short", "long", "429", "", ok("b", "abb", 10)},
		{"both_short", "429", "429", "", ok("a", "aba", 10)},
		{"both_long", "long", "long", "", long("ab", 0)},
		{"short_then_bad", "429", "400", "", bad("ab", 0)},
		{"zero_then_short", "zero", "429", "", ok("b", "abab", 10)},
		{"zero_alone", "zero", "spent", "", routeAnswer{429, "slow_down", "", "", "aaaa", 0}},
		{"bare_then_long", "bare", "long", "", ok("a", "aba", 10)},
		{"first_bad", "400", "ok", "", bad("a", 0)},
		{"sibling_free", "paused", "", "ok", ok("c", "c", 0)},
		{"sibling_paused", "429", "", "paused", ok("a", "aa", 10)},
		{"sibling_spent", "429", "long", "spent", ok("a", "aba", 10)},
		{"sibling_held", "paused", "", "held", ok("a", "a", 10)},
		{"sibling_off", "paused", "", "off", ok("a", "a", 10)},
		{"sibling_retry", "429", "long", "long", ok("a", "acba", 10)},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", row.name, stream), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					got := row.run(t, stream)
					t.Logf("matrix %s %t %d %q %q %q %q %s", row.name, stream, got.status, got.code, got.retryAfter, got.served, got.attempts, got.wait)
					if got != row.want {
						t.Errorf("got %+v, want %+v", got, row.want)
					}
				})
			})
		}
	}
}

func (s routeScript) run(t *testing.T, stream bool) routeAnswer {
	const first = codexModel
	second, fallback := budgetModel, "claude"
	if s.second == "fresh" {
		second, fallback = "gpt-6.3-astra", "codex"
	}
	r := newModelRouteTest(t, first, second)
	r.manager.SetRetryConfig(3, 10*time.Second, 0)
	budget := &managerBudget{}
	r.manager.SetKeyBudget(budget)
	actions := map[string]string{}
	add := func(id, provider, model, script string) {
		if script == "" {
			return
		}
		initial, action, _ := strings.Cut(script, "/")
		login := &Auth{ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, "priority": map[string]string{"a": "2", "c": "1"}[id]}}
		switch initial {
		case "off":
			r.switchedOff(id, provider, nil)
			return
		case "held":
			budget.withheld = append(budget.withheld, id)
		case "paused", "spent":
			delay := 10 * time.Second
			message := "brief throttle"
			if initial == "spent" {
				delay = time.Hour
				message = `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`
			}
			opens := time.Now().Add(delay)
			login.ModelStates = map[string]*ModelState{model: {Unavailable: true, Status: StatusError, NextRetryAfter: opens, Quota: QuotaState{Exceeded: true, NextRecoverAt: opens}, LastError: &Error{HTTPStatus: 429, Message: message}}}
		default:
			action = initial
		}
		if action == "zero" {
			login.Metadata = map[string]any{"disable_cooling": true}
		}
		actions[id] = action
		r.add(login, model)
	}
	add("a", "codex", first, s.first)
	add("b", fallback, second, s.second)
	add("c", "codex", first, s.sibling)
	var outcome routeAnswer
	r.before = func(ctx context.Context, login *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
		id := login.ID
		outcome.attempts += id
		action := actions[id]
		delete(actions, id)
		delete(r.fail, id)
		switch action {
		case "", "ok":
			outcome.served = id
		case "400":
			r.fail[id] = &Error{HTTPStatus: 400, Code: "prompt_too_long", Message: "prompt is too long"}
		case "busy_transport":
			delay := 10 * time.Second
			r.manager.MarkResult(ctx, Result{AuthID: id, Provider: login.Provider, Model: req.Model, Error: &Error{HTTPStatus: 429, Message: "another request was throttled"}, RetryAfter: &delay})
			fallthrough
		case "transport":
			r.fail[id] = io.ErrUnexpectedEOF
		case "zero":
			actions[id] = "zero"
			fallthrough
		case "bare":
			r.fail[id] = &Error{HTTPStatus: 429, Code: "slow_down", Message: "slow down"}
		case "fresh":
			r.fail[id] = &retryAfterStatusError{status: 429, message: `{"error":{"type":"usage_limit_reached","resets_in_seconds":2}}`, retryAfter: 2 * time.Second}
		case "408", "429", "500", "long":
			status := map[string]int{"408": 408, "429": 429, "500": 500, "long": 429}[action]
			delay := 10 * time.Second
			if action == "long" {
				delay = time.Minute
			}
			r.fail[id] = &retryAfterStatusError{status: status, message: `{"error":{"code":"slow_down"}}`, retryAfter: delay}
		default:
			t.Fatalf("unknown response %q", action)
		}
	}
	start := time.Now()
	err := runRouteRequest(t.Context(), r.manager, first, stream)
	outcome.wait = time.Since(start)
	if err == nil {
		outcome.status = http.StatusOK
		return outcome
	}
	if refusal, ok := refusalOn(codexPath, err); ok {
		answer := refusal.answer(codexPath, time.Now())
		outcome.status = answer.status
		outcome.code = ojson.GetBytes(answer.body, "error.code").String()
		outcome.retryAfter = answer.headers["Retry-After"]
		return outcome
	}
	outcome.status = statusCodeFromError(err)
	outcome.code = errorCodeFromError(err)
	if outcome.status == 0 && isAuthUnavailableError(err) {
		outcome.status = http.StatusServiceUnavailable
	}
	if outcome.code == "" {
		outcome.code = ojson.Get(err.Error(), "error.code").String()
	}
	outcome.retryAfter = SafeResponseHeaders(err).Get("Retry-After")
	return outcome
}

func runRouteRequest(ctx context.Context, m *Manager, model string, stream bool) error {
	return runProviderRouteRequest(ctx, m, "codex", model, stream)
}

func runProviderRouteRequest(ctx context.Context, m *Manager, provider, model string, stream bool) error {
	req := cliproxyexecutor.Request{Model: model}
	if !stream {
		_, err := m.Execute(ctx, []string{provider}, req, cliproxyexecutor.Options{})
		return err
	}
	result, err := m.ExecuteStream(ctx, []string{provider}, req, cliproxyexecutor.Options{Stream: true})
	if result != nil {
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				err = chunk.Err
			}
		}
	}
	return err
}

func TestGoogleTimestampHonorsTheRetryCeiling(t *testing.T) {
	for _, row := range []struct {
		reason string
		delay  time.Duration
	}{
		{"RATE_LIMIT_EXCEEDED", 5 * time.Minute},
		{"QUOTA_EXHAUSTED", 5 * time.Minute},
		{"RATE_LIMIT_EXCEEDED", 150 * time.Minute},
		{"QUOTA_EXHAUSTED", 150 * time.Minute},
	} {
		for _, stamp := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/timestamp=%t/stream=%t", row.reason, row.delay, stamp, stream), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						testGoogleReset(t, row.reason, row.delay, stamp, stream)
					})
				})
			}
		}
	}
}

func testGoogleReset(t *testing.T, reason string, delay time.Duration, stamp, stream bool) {
	const model = "gemini-4-neon"
	const provider = "antigravity"
	r := newModelRouteTest(t, model)
	r.manager.SetRetryConfig(1, 3*time.Hour, 0)
	r.add(&Auth{ID: "one", Provider: provider, Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}, model)
	start := time.Now()
	reset := start.Add(delay)
	metadata := fmt.Sprintf(`"quotaResetDelay":%q`, delay.String())
	if stamp {
		metadata = fmt.Sprintf(`"quotaResetTimeStamp":%q`, reset.Format(time.RFC3339Nano))
	}
	message := fmt.Sprintf(`{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q,"metadata":{%s}}]}}`, reason, metadata)
	if stamp {
		r.fail["one"] = &Error{HTTPStatus: 429, Message: message}
	} else {
		r.fail["one"] = &retryAfterStatusError{status: 429, message: message, retryAfter: delay}
	}
	err := runProviderRouteRequest(t.Context(), r.manager, provider, model, stream)
	got := SafeResponseHeaders(err).Get("Retry-After")
	want := fmt.Sprint(int(delay.Seconds()))
	t.Logf("google %s %s %t %t %d %q %d %s", reason, delay, stamp, stream, statusCodeFromError(err), got, len(r.calls), time.Since(start))
	if statusCodeFromError(err) != 429 || time.Since(start) != 0 {
		t.Errorf("want immediate 429, got %v after %s", err, time.Since(start))
	}
	r.wantCalls("one@" + model)
	a, _ := r.manager.GetByID("one")
	if !a.ModelStates[model].NextRetryAfter.Equal(reset) || !a.ModelStates[model].Quota.NextRecoverAt.Equal(reset) {
		t.Errorf("lost reset: %+v", a.ModelStates[model].Quota)
	}
	if got != want {
		t.Errorf("Retry-After = %q, want %s", got, want)
	}
	if reason == "QUOTA_EXHAUSTED" {
		refused := r.manager.whyNoLogin(t.Context(), &Error{Code: "auth_unavailable", Message: "no auth available"}, stepsOf([]string{provider}, model), cliproxyexecutor.Options{})
		quota, ok := refusalOn(codexPath, refused)
		if !ok {
			t.Fatalf("missing quota: %v", refused)
		}
		answer := quota.answer(codexPath, time.Now())
		if answer.headers["Retry-After"] != want || ojson.GetBytes(answer.body, "error.resets_at").Int() != reset.Unix() {
			t.Errorf("wrong reset: %s", answer.body)
		}
	}
}
