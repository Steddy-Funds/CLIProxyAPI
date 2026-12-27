package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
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
	for _, scenario := range []string{"one step", "fallback", "free opens first", "bound reopens"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRouteRetrySessionBinding(t, scenario) })
		})
	}
}

func testRouteRetrySessionBinding(t *testing.T, scenario string) {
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
	if scenario == "free opens first" || scenario == "bound reopens" {
		bound.ModelStates = pauseForRouteTest("gpt-bound", time.Minute)
	}
	r.add(bound, "gpt-bound")
	if scenario == "free opens first" {
		r.add(&Auth{ID: "free", Provider: "codex", Status: StatusActive, ModelStates: pauseForRouteTest("gpt-bound", 300*time.Millisecond)}, "gpt-bound")
	} else {
		r.login("free", "codex", "gpt-bound")
	}
	switch scenario {
	case "fallback":
		r.add(&Auth{ID: "later", Provider: "claude", Status: StatusActive, ModelStates: pauseForRouteTest("claude-later", time.Minute)}, "claude-later")
	case "bound reopens":
		r.login("later", "claude", "claude-later")
		r.before = func(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
			if a.ID == "later" {
				r.manager.MarkResult(ctx, Result{AuthID: "bound", Provider: "codex", Model: "gpt-bound", Success: true})
			}
		}
		r.fail["later"] = &retryAfterStatusError{status: 429, message: "temporarily unavailable", retryAfter: time.Minute}
	}
	start := time.Now()
	_, err := r.manager.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-bound"}, opts)
	if scenario == "free opens first" {
		if err == nil || time.Since(start) != 0 {
			t.Errorf("want an immediate refusal, got %v after %s", err, time.Since(start))
		}
		r.wantCalls()
		return
	}
	if scenario == "bound reopens" {
		if err != nil || time.Since(start) != 0 {
			t.Errorf("want the reopened login, got %v after %s", err, time.Since(start))
		}
		r.wantCalls("later@claude-later", "bound@gpt-bound")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	r.wantCalls("bound@gpt-bound")
}

func TestRouteRetryRetainsTheFirstLocalRefusalWithTheRemainingTime(t *testing.T) {
	for _, kind := range []string{"cooldown", "used_up", "budget", "terminated"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModelRouteTest(t, codexModel, budgetModel)
				r.manager.SetRetryConfig(1, 10*time.Second, 0)
				r.login("open", "codex", codexModel)
				r.add(&Auth{ID: "waiting", Provider: "claude", ModelStates: pauseForRouteTest(budgetModel, 10*time.Second)}, budgetModel)
				req := cliproxyexecutor.Request{Model: codexModel}
				opts := cliproxyexecutor.Options{}
				plan, _ := r.manager.modelRoutePlan(t.Context(), []string{"codex"}, req, opts)
				refusal := NewModelCooldownError(codexModel, "codex", 30*time.Second)
				switch kind {
				case "used_up":
					refusal = &NoLogin{err: refusal, usedUp: true, toldWhen: true, now: time.Now(), opens: time.Now().Add(30 * time.Second)}
				case "budget":
					refusal = budgetDenial("codex")
				}
				calls := 0
				start := time.Now()
				_, err := executeModelRoute(r.manager, t.Context(), plan, req, opts, func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					calls++
					if calls == 1 {
						return nil, refusal
					}
					if kind == "terminated" {
						return nil, markContinuityTerminatedError(errors.New("continuity stopped"))
					}
					return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
				})
				if time.Since(start) != 10*time.Second {
					t.Fatalf("waited %s", time.Since(start))
				}
				switch kind {
				case "terminated":
					if !IsContinuityTerminatedError(err) {
						t.Errorf("lost continuity termination: %v", err)
					}
				case "budget":
					if err != refusal {
						t.Errorf("lost first refusal: %v", err)
					}
				default:
					if got := SafeResponseHeaders(err).Get("Retry-After"); got != "20" {
						t.Errorf("Retry-After = %q, want 20 (%v)", got, err)
					}
					if kind == "used_up" {
						noLogin, ok := errors.AsType[*NoLogin](err)
						if !ok {
							t.Fatal(err)
						}
						if wait, known := noLogin.OpensIn(); !known || wait != 20*time.Second {
							t.Errorf("opens in %s, known=%t", wait, known)
						}
						if answer, ok := refusalOn(codexPath, err); !ok || answer.answer(codexPath, time.Now()).headers["Retry-After"] != "61" {
							t.Errorf("expected the Codex minimum, got %v", err)
						}
					}
				}
			})
		})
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

func TestRouteRetryReportsTheFinalLoginState(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, off := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/off=%t", stream, off), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newModelRouteTest(t, codexModel)
					r.manager.SetRetryConfig(1, 10*time.Second, 0)
					r.loginAs("short", "codex", func(a *Auth) { a.ModelStates = pauseForRouteTest(codexModel, 10*time.Second) })
					done := make(chan error, 1)
					go func() { done <- runRouteRequest(t.Context(), r.manager, codexModel, stream) }()
					synctest.Wait()
					if off {
						a, _ := r.manager.GetByID("short")
						a.Disabled, a.Status, a.StatusMessage = true, StatusDisabled, "disabled via management API"
						a.Metadata = map[string]any{"disabled": true}
						if _, err := r.manager.Update(t.Context(), a); err != nil {
							t.Fatal(err)
						}
						registry.GetGlobalRegistry().UnregisterClient("short")
					} else {
						delay := time.Hour
						r.manager.MarkResult(t.Context(), Result{AuthID: "short", Provider: "codex", Model: codexModel, Error: &Error{HTTPStatus: 429, Message: `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`}, RetryAfter: &delay})
					}
					err := <-done
					if off {
						if _, ok := errors.AsType[*LoginsOff](err); !ok {
							t.Errorf("want logins off, got %v", err)
						}
					} else if refusal, ok := errors.AsType[*NoLogin](err); !ok || !refusal.usedUp || !refusal.toldWhen {
						t.Errorf("want the new used-up quota, got %v", err)
					}
					r.wantCalls()
				})
			})
		}
	}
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

func TestRouteRetryWaitsOnlyForACompatibleLogin(t *testing.T) {
	for _, scenario := range []string{"video", "refused"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModelRouteTest(t, codexModel, budgetModel)
				r.manager.SetRetryConfig(3, 10*time.Second, 0)
				r.loginAs("allowed", "codex", func(a *Auth) {
					a.Metadata = map[string]any{"account_id": "fixture"}
					a.ModelStates = pauseForRouteTest(codexModel, 10*time.Second)
				})
				ctx := withRequestRefusedAuths(t.Context())
				if scenario == "video" {
					ctx = codexvideo.WithFile(ctx, "file-test", []byte("fixture"))
					r.add(&Auth{ID: "excluded", Provider: "codex", Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}}, codexModel)
				} else {
					r.login("excluded", "codex", codexModel)
					recordRequestRetryRefusedAuth(ctx, "excluded")
				}
				start := time.Now()
				if err := runRouteRequest(ctx, r.manager, codexModel, false); err != nil {
					t.Fatal(err)
				}
				if time.Since(start) != 10*time.Second {
					t.Fatalf("waited %s", time.Since(start))
				}
				r.wantCalls("allowed@" + codexModel)
			})
		})
	}
}

func TestRouteRetryLogsTheProviderAndOutcomeOfEachWait(t *testing.T) {
	for _, scenario := range []string{"inside step", "direct", "count", "canceled", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hook := setupTestLoggerHook(t)
				log.SetLevel(log.InfoLevel)
				r := newModelRouteTest(t, codexModel)
				r.manager.SetRetryConfig(1, 10*time.Second, 0)
				r.loginAs("one", "codex", func(a *Auth) {
					if scenario != "inside step" {
						a.ModelStates = pauseForRouteTest(codexModel, 10*time.Second)
					}
				})
				r.before = func(_ context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
					if scenario == "inside step" && len(r.calls) == 1 {
						r.fail[a.ID] = &retryAfterStatusError{status: 429, message: "brief pause", retryAfter: 10 * time.Second}
					} else {
						delete(r.fail, a.ID)
					}
				}
				req := cliproxyexecutor.Request{Model: codexModel}
				ctx := WithModelRoutingExempt(t.Context())
				providers := []string{"claude", "codex"}
				want, ms := "served", int64(10000)
				var err error
				switch scenario {
				case "inside step":
					err = runRouteRequest(t.Context(), r.manager, codexModel, false)
				case "direct":
					_, err = r.manager.Execute(ctx, providers, req, cliproxyexecutor.Options{})
				case "count":
					_, err = r.manager.ExecuteCount(ctx, providers, req, cliproxyexecutor.Options{})
				case "canceled":
					want, ms = "canceled", 1000
					canceled, cancel := context.WithTimeout(ctx, time.Second)
					defer cancel()
					_, err = r.manager.Execute(canceled, providers, req, cliproxyexecutor.Options{})
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatal(err)
					}
					err = nil
				case "expired":
					ctx, waits := withCooldownWaits(ctx, codexModel, providers)
					session := &continuitySession{deadline: time.Now().Add(-time.Second)}
					_, err = r.manager.waitForContinuityBoundedCooldown(ctx, session, time.Second, time.Second)
					if err != nil || !session.budgetExhausted || len(waits.waits) != 0 {
						t.Fatalf("expired wait recorded: %+v, %v", waits.waits, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, entry := range hook.AllEntries() {
					if entry.Message != "model cooldown wait" {
						continue
					}
					n++
					d := entry.Data
					if d["provider"] != "codex" || d["outcome"] != want || d["wait_ms"] != ms || d["wait_round"] != 1 || d["requested_model"] != codexModel || d["waited_model"] != codexModel {
						t.Errorf("incorrect wait fields: %v", d)
					}
				}
				if n != 1 {
					t.Errorf("got %d waits, want one", n)
				}
			})
		})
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

func TestRouteRetryRetainsTheAttemptedVariantAcrossTheRelaxedPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "gemini-4-neon"
		r := newModelRouteTest(t, model, "backup")
		r.manager.SetRetryConfig(3, 10*time.Second, 1)
		r.login("regular", "antigravity", model)
		r.add(&Auth{ID: "low", Provider: "antigravity", Attributes: map[string]string{"priority": "100"}}, model)
		r.manager.SetAntigravityModelQuota("low", time.Now(), map[string]AntigravityModelQuota{model: {RemainingFraction: .05}})
		r.login("other", "claude", "backup")
		r.fail["other"] = &retryAfterStatusError{status: 429, message: "later", retryAfter: time.Minute}
		r.fail["low"] = &retryAfterStatusError{status: 429, message: "later", retryAfter: time.Minute}
		start := time.Now()
		r.before = func(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
			if a.ID == "regular" {
				cliproxyexecutor.SetUpstreamAttemptModel(ctx, model+"-high")
				if time.Since(start) < 10*time.Second {
					r.fail[a.ID] = &retryAfterStatusError{status: 429, message: "brief throttle", retryAfter: 10 * time.Second}
				} else {
					delete(r.fail, a.ID)
				}
			}
		}
		r.execute(model, "antigravity")
		r.wantCalls("regular@"+model, "other@backup", "low@"+model, "regular@"+model)
		if time.Since(start) != 10*time.Second {
			t.Errorf("waited %s", time.Since(start))
		}
	})
}
