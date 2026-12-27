package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func pauseForRouteTest(model string, duration time.Duration) map[string]*ModelState {
	opens := time.Now().Add(duration)
	return map[string]*ModelState{model: {
		Unavailable: true, Status: StatusError, NextRetryAfter: opens,
		Quota:     QuotaState{Exceeded: true, NextRecoverAt: opens},
		LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"},
	}}
}

func TestRouteRetryKeepsTheEarlierStepWhenTheLastFails(t *testing.T) {
	for _, status := range []int{429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			r := newModelRouteTest(t, "gpt-first", "claude-last")
			r.manager.SetRetryConfig(1, time.Second, 0)
			r.add(&Auth{ID: "first", Provider: "codex", Status: StatusActive, ModelStates: pauseForRouteTest("gpt-first", 300*time.Millisecond)}, "gpt-first")
			r.login("last", "claude", "claude-last")
			r.fail["last"] = &retryAfterStatusError{status: status, message: "temporarily unavailable", retryAfter: time.Minute}
			r.execute("gpt-first", "codex")
			r.wantCalls("last@claude-last", "first@gpt-first")
		})
	}
}

func TestRouteRetryUsesTheSessionBinding(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			testRouteRetrySessionBinding(t, fallback)
		})
	}
}

func testRouteRetrySessionBinding(t *testing.T, fallback bool) {
	r := newModelRouteTest(t, "gpt-bound", "claude-later")
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, TTL: time.Hour, RebindOn: SessionAffinityRebindOnNever})
	defer selector.Stop()
	r.manager.SetSelector(selector)
	r.manager.SetRetryConfig(2, time.Second, 0)
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"conversation"}}, Metadata: map[string]any{}}
	bound := &Auth{ID: "bound", Provider: "codex", Status: StatusActive}
	if _, err := selector.Pick(t.Context(), "mixed", "gpt-bound", opts, []*Auth{bound}); err != nil {
		t.Fatal(err)
	}
	if got, ok := selector.peekRequestBinding([]string{"codex"}, "gpt-bound", opts); !ok || got != "bound" {
		t.Fatalf("missing session binding %q", got)
	}
	bound.ModelStates = pauseForRouteTest("gpt-bound", 300*time.Millisecond)
	r.add(bound, "gpt-bound")
	r.login("free", "codex", "gpt-bound")
	if fallback {
		r.add(&Auth{ID: "later", Provider: "claude", Status: StatusActive, ModelStates: pauseForRouteTest("claude-later", time.Minute)}, "claude-later")
	}
	_, err := r.manager.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-bound"}, opts)
	if err != nil {
		t.Fatal(err)
	}
	r.wantCalls("bound@gpt-bound")
}

func TestRouteRetryReturnsTheOriginalRefusal(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, budgeted := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/budget=%t", stream, budgeted), func(t *testing.T) {
				r := newModelRouteTest(t, "gpt-asked", "claude-other")
				r.manager.SetRetryConfig(1, time.Second, 0)
				budget := &managerBudget{}
				if budgeted {
					r.login("other", "claude", "claude-other")
					budget.providers = []string{"claude"}
				}
				r.manager.SetKeyBudget(budget)
				r.add(&Auth{ID: "short", Provider: "codex", Status: StatusActive, ModelStates: pauseForRouteTest("gpt-asked", 300*time.Millisecond)}, "gpt-asked")
				r.fail["short"] = &retryAfterStatusError{status: 429, message: "new refusal", retryAfter: time.Minute}
				req := cliproxyexecutor.Request{Model: "gpt-asked"}
				var err error
				if stream {
					var result *cliproxyexecutor.StreamResult
					result, err = r.manager.ExecuteStream(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{Stream: true})
					if result != nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
				} else {
					_, err = r.manager.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
				}
				if budgeted {
					if denied, ok := errors.AsType[*BudgetDenied](err); !ok || denied.Provider != "claude" || denied.Reason != BudgetReasonPace {
						t.Errorf("want original budget refusal, got %v", err)
					}
				} else if err == nil || !isAuthUnavailableError(err) {
					t.Errorf("want auth_unavailable, got %v", err)
				}
				r.wantCalls("short@gpt-asked")
				budget.wantNothingReserved(t)
			})
		}
	}
}

func TestRouteRetryCancellationKeepsItsCause(t *testing.T) {
	r := newModelRouteTest(t, "gpt-first", "claude-last")
	r.manager.SetRetryConfig(3, 30*time.Second, 0)
	r.login("first", "codex", "gpt-first")
	r.fail["first"] = &retryAfterStatusError{status: 429, message: "wait", retryAfter: 12 * time.Second}
	r.add(&Auth{ID: "later", Provider: "claude", Status: StatusActive, ModelStates: pauseForRouteTest("claude-last", time.Minute)}, "claude-last")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := r.manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-first"}, cliproxyexecutor.Options{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want cancellation, got %v", err)
	}
	r.wantCalls("first@gpt-first")
}

func TestRouteRetryKeepsTheOriginalReasonWhenQuotaRunsOut(t *testing.T) {
	r := newModelRouteTest(t, codexModel)
	r.manager.SetRetryConfig(1, time.Second, 0)
	r.loginAs("short", "codex", func(a *Auth) {
		a.ModelStates = pauseForRouteTest(codexModel, 300*time.Millisecond)
	})
	r.fail["short"] = &retryAfterStatusError{status: 429, message: `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`, retryAfter: time.Hour}
	call := func() error {
		_, err := r.manager.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: codexModel}, cliproxyexecutor.Options{})
		return err
	}
	err := call()
	if _, changed := errors.AsType[*NoLogin](err); changed || !isAuthUnavailableError(err) {
		t.Errorf("want the original auth_unavailable, got %v", err)
	}
	if refusal, ok := errors.AsType[*NoLogin](call()); !ok || !refusal.usedUp {
		t.Error("the next request should see the new quota state")
	}
	r.wantCalls("short@" + codexModel)
}

func TestRouteRetrySkipsLoginsWithoutAnotherRound(t *testing.T) {
	r := newModelRouteTest(t, "gpt-first", "claude-last")
	r.manager.SetRetryConfig(2, time.Second, 0)
	r.add(&Auth{ID: "earlier", Provider: "codex", Status: StatusActive, Metadata: map[string]any{"request_retry": float64(0)}, ModelStates: pauseForRouteTest("gpt-first", 150*time.Millisecond)}, "gpt-first")
	r.add(&Auth{ID: "permitted", Provider: "claude", Status: StatusActive, ModelStates: pauseForRouteTest("claude-last", 400*time.Millisecond)}, "claude-last")
	r.execute("gpt-first", "codex")
	r.wantCalls("permitted@claude-last")
}

func TestRouteRetryRevisitsAStepThatReopenedDuringThePass(t *testing.T) {
	r := newModelRouteTest(t, "gpt-first", "claude-last")
	r.manager.SetRetryConfig(1, time.Second, 0)
	r.add(&Auth{ID: "first", Provider: "codex", Status: StatusActive, ModelStates: pauseForRouteTest("gpt-first", time.Second)}, "gpt-first")
	r.login("last", "claude", "claude-last")
	r.before = func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
		if auth.ID == "last" {
			r.manager.MarkResult(ctx, Result{AuthID: "first", Provider: "codex", Model: "gpt-first", Success: true})
		}
	}
	r.fail["last"] = &retryAfterStatusError{status: 429, message: "later", retryAfter: time.Minute}
	r.execute("gpt-first", "codex")
	r.wantCalls("last@claude-last", "first@gpt-first")
}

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
