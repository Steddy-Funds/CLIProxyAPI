package auth

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestGoogleAbsoluteResetIsTheCooldown(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	until := now.Add(4*time.Minute + 500*time.Millisecond)
	detail := fmt.Sprintf(`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":%q}}`, until.Format(time.RFC3339Nano))
	for name, body := range map[string]string{
		"error":  `{"error":{"details":[` + detail + `]}}`,
		"later":  `[{},{"response":{"error":{"details":[` + detail + `]}}}]`,
		"direct": `{"details":[` + detail + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			login := &Auth{ID: "google", Provider: "antigravity"}
			refusal := &Error{HTTPStatus: 429, Message: body}
			ApplyCredentialResult(login, Result{Provider: login.Provider, Model: "model", Error: refusal}, now, CredentialResultPolicy{})
			state := login.ModelStates["model"]
			if !state.NextRetryAfter.Equal(until) || !state.Quota.NextRecoverAt.Equal(until) || state.Quota.BackoffLevel != 0 {
				t.Errorf("want Google's reset at %s, got %+v", until, state.Quota)
			}
			account := &Auth{ID: "login", Provider: "antigravity"}
			ApplyCredentialResult(account, Result{Provider: account.Provider, Error: refusal}, now, CredentialResultPolicy{})
			if !account.Quota.NextRecoverAt.Equal(until) || !account.NextRetryAfter.Equal(until) {
				t.Errorf("credential should open at %s, got %s", until, account.NextRetryAfter)
			}
		})
	}
}

func TestGooglePastResetDoesNotNameOurBackoff(t *testing.T) {
	now := time.Now()
	login := &Auth{ID: "google", Provider: "antigravity", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	refusal := &Error{HTTPStatus: 429, Message: `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":"2020-01-01T00:00:00Z"}}]}}`}
	ApplyCredentialResult(login, Result{Provider: login.Provider, Model: "model", Error: refusal}, now, CredentialResultPolicy{})
	block := whyLoginIsBlocked(t.Context(), login, "model", now, cliproxyexecutor.Options{})
	if block.why != limitUsedUp || block.toldWhen {
		t.Errorf("want no known reset, got %+v", block)
	}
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

func TestGoogleResetAndRetryAfterShareTheSameFloor(t *testing.T) {
	now := time.Now().UTC()
	for _, model := range []string{"", "model"} {
		for _, withHeader := range []bool{false, true} {
			t.Run(fmt.Sprintf("model=%s/header=%t", model, withHeader), func(t *testing.T) {
				login := &Auth{ID: "google", Provider: "antigravity", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}, Quota: QuotaState{BackoffLevel: 2}}
				if model != "" {
					login.ModelStates = map[string]*ModelState{model: {Quota: QuotaState{BackoffLevel: 2}}}
				}
				stamp := now.Add(50 * time.Millisecond)
				want := now.Add(10 * time.Second)
				var hint *time.Duration
				if withHeader {
					delay := time.Minute
					hint = &delay
					stamp = now.Add(2 * time.Minute)
					want = now.Add(delay)
				}
				body := fmt.Sprintf(`{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":%q}}]}}`, stamp.Format(time.RFC3339Nano))
				ApplyCredentialResult(login, Result{Provider: login.Provider, Model: model, Error: &Error{HTTPStatus: 429, Message: body}, RetryAfter: hint}, now, CredentialResultPolicy{})
				got := login.NextRetryAfter
				if model != "" {
					got = login.ModelStates[model].NextRetryAfter
				}
				if !got.Equal(want) {
					t.Errorf("got %s, want %s", got, want)
				}
				block := whyLoginIsBlocked(t.Context(), login, model, now.Add(time.Second), cliproxyexecutor.Options{})
				if block.why != limitUsedUp || !block.toldWhen || !block.opens.Equal(want) {
					t.Errorf("unknown reset: %+v", block)
				}
			})
		}
	}
}
