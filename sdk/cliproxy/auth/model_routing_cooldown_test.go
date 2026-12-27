package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestModelRouteWaitKeepsTheRetryAndBudgetLimits(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		retries                             int
		interval                            time.Duration
		disableLoginRetry, usedUp, withheld bool
	}{
		{name: "no retries", interval: 30 * time.Second},
		{name: "no wait", retries: 3},
		{name: "too long", retries: 3, interval: time.Second},
		{name: "this login has no retries", retries: 3, interval: 30 * time.Second, disableLoginRetry: true},
		{name: "used up even with a short reset", retries: 3, interval: 30 * time.Second, usedUp: true},
		{name: "withheld by the budget", retries: 3, interval: 30 * time.Second, withheld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, codexModel)
			r.manager.SetRetryConfig(tc.retries, tc.interval, 0)
			r.loginAs("login", "codex", func(a *Auth) {
				if tc.disableLoginRetry {
					a.Metadata = map[string]any{"request_retry": float64(0)}
				}
			})
			failure := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "slow down"}
			if tc.usedUp {
				failure.Message = `{"error":{"type":"usage_limit_reached","resets_in_seconds":15}}`
			}
			delay := 15 * time.Second
			r.manager.MarkResult(t.Context(), Result{AuthID: "login", Provider: "codex", Model: codexModel, RetryAfter: &delay, Error: failure})
			budget := &managerBudget{}
			if tc.withheld {
				budget.providers = []string{"codex"}
			}
			r.manager.SetKeyBudget(budget)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := r.manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: codexModel}, cliproxyexecutor.Options{})
			r.wantCalls()
			if err == nil || ctx.Err() != nil {
				t.Fatalf("want immediate refusal, got %v, context %v", err, ctx.Err())
			}
			if _, denied := errors.AsType[*BudgetDenied](err); denied != tc.withheld {
				t.Fatalf("budget denial %t: %v", denied, err)
			}
			if login, ok := errors.AsType[*NoLogin](err); ok != tc.usedUp || ok && !login.usedUp {
				t.Fatalf("want used up %t: %v", tc.usedUp, err)
			}
			budget.wantNothingReserved(t)
		})
	}
}

func TestModelRouteWaitReleasesTheBudgetWhenTheCallerLeaves(t *testing.T) {
	for _, stream := range []bool{false, true} {
		r := newModelRouteTest(t, codexModel)
		r.manager.SetRetryConfig(3, 30*time.Second, 0)
		r.loginAs("waiting", "codex", nil)
		delay := 15 * time.Second
		r.manager.MarkResult(t.Context(), Result{AuthID: "waiting", Provider: "codex", Model: codexModel, RetryAfter: &delay,
			Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "slow down"}})
		budget := &managerBudget{}
		r.manager.SetKeyBudget(budget)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		req := cliproxyexecutor.Request{Model: codexModel}
		var err error
		if stream {
			_, err = r.manager.ExecuteStream(ctx, []string{"codex"}, req, cliproxyexecutor.Options{Stream: true})
		} else {
			_, err = r.manager.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
		}
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || budget.admitted.Load() != 1 || budget.ended.Load() != 1 {
			t.Errorf("stream %t: got %v, %d reservations, %d ended", stream, err, budget.admitted.Load(), budget.ended.Load())
		}
		r.wantCalls()
	}
}
