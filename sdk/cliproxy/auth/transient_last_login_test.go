package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const lastLoginModel = "gpt-6.3-astra"

const codexStreamReset = `Post "https://chatgpt.com/backend-api/codex/responses": stream error: stream ID 1; PROTOCOL_ERROR; received from peer`

func lastLoginManager(t *testing.T, exec scriptedFailoverExecutor) *Manager {
	t.Helper()
	withQuotaCooldownEnabled(t)
	prev := transientErrorCooldownSeconds.Swap(0)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prev) })
	selector := NewSessionAffinitySelector(&WeightedRoundRobinSelector{})
	t.Cleanup(selector.Stop)
	m := NewManager(nil, selector, nil)
	m.SetRetryConfig(3, 30*time.Second, 0)
	exec.provider = "codex"
	m.RegisterExecutor(exec)
	registerInFlightAuth(t, m, "only-login", "codex", lastLoginModel)
	registerInFlightAuth(t, m, "other-model", "codex", "unrelated-model")
	return m
}

func markLastLoginFailure(m *Manager, status int) {
	m.MarkResult(context.Background(), Result{AuthID: "only-login", Provider: "codex", Model: lastLoginModel, Error: &Error{HTTPStatus: status, Message: "upstream unavailable"}})
}

func executeLastLogin(ctx context.Context, m *Manager) error {
	_, err := m.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{})
	return err
}

func lastLoginState(t *testing.T, m *Manager) *ModelState {
	t.Helper()
	login, ok := m.GetByID("only-login")
	if !ok || login.ModelStates[lastLoginModel] == nil {
		t.Fatal("no model state for only-login")
	}
	return login.ModelStates[lastLoginModel]
}

func TestLastLoginTransientBurst(t *testing.T) {
	for _, status := range []int{503, 520, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const burst = 15
				var attempts atomic.Int32
				release := make(chan struct{})
				m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					if attempts.Add(1) <= burst {
						<-release
						if status == 0 {
							return cliproxyexecutor.Response{}, errors.New(codexStreamReset)
						}
						return cliproxyexecutor.Response{}, &Error{HTTPStatus: status, Message: "upstream unavailable"}
					}
					return cliproxyexecutor.Response{Payload: []byte("recovered")}, nil
				}})
				done := make(chan error, burst)
				for range burst {
					go func() { done <- executeLastLogin(t.Context(), m) }()
				}
				synctest.Wait()
				if got := attempts.Load(); got != burst {
					close(release)
					t.Fatalf("only %d requests reached the upstream together", got)
				}
				start := time.Now()
				release <- struct{}{}
				synctest.Wait()
				<-time.After(250 * time.Millisecond)
				close(release)
				synctest.Wait()
				state := lastLoginState(t, m)
				if got := state.NextRetryAfter.Sub(start); got != 2*time.Second {
					t.Errorf("%d simultaneous failures set cooldown to %s from first failure, want 2s", burst, got)
				}
				if err := executeLastLogin(t.Context(), m); err != nil {
					t.Errorf("next call failed after %s: %v", time.Since(start), err)
				}
				for range burst {
					if err := <-done; (err != nil) != (status != 503) {
						t.Fatalf("originating %d call returned %v", status, err)
					}
				}
				if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 3*time.Second {
					t.Fatalf("recovered after %s, want one short cooldown", elapsed)
				}
				login, _ := m.GetByID("only-login")
				var recentFailed int64
				for _, b := range login.RecentRequestsSnapshot(time.Now()) {
					recentFailed += b.Failed
				}
				if login.Failed != burst || recentFailed != burst {
					t.Fatalf("failed count = %d, recent = %d, want %d", login.Failed, recentFailed, burst)
				}
			})
		})
	}
}

func TestLastLoginRepeatedTransient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts []time.Time
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			attempts = append(attempts, time.Now())
			if len(attempts) == 5 {
				return cliproxyexecutor.Response{}, nil
			}
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: 503, Message: "still unavailable"}
		}})
		if err := executeLastLogin(t.Context(), m); err == nil || len(attempts) != 4 {
			t.Fatalf("persistent outage: got %d attempts, err %v, want four failed attempts", len(attempts), err)
		}
		for i, seconds := range []int{2, 5, 15} {
			want := time.Duration(seconds) * time.Second
			if got := attempts[i+1].Sub(attempts[i]); got < want || got > want+min(want/4, 2*time.Second) {
				t.Fatalf("retry %d after %s, want %s plus jitter", i+1, got, want)
			}
		}
		if got := time.Until(lastLoginState(t, m).NextRetryAfter); got != time.Minute {
			t.Fatalf("fourth failure cooldown = %s, want 1m", got)
		}
		<-time.After(time.Minute)
		if err := executeLastLogin(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		m.SetRetryConfig(0, 30*time.Second, 0)
		if err := executeLastLogin(t.Context(), m); err == nil || time.Until(lastLoginState(t, m).NextRetryAfter) != 2*time.Second {
			t.Fatalf("success did not reset the next failure to 2s, err %v", err)
		}
	})
}

func TestLastLoginStreamResetLadder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts []time.Time
		var recovered atomic.Bool
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			attempts = append(attempts, time.Now())
			if recovered.Load() {
				return cliproxyexecutor.Response{}, nil
			}
			return cliproxyexecutor.Response{}, errors.New(codexStreamReset)
		}})
		var waited time.Duration
		for i, next := range []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, time.Minute} {
			if err := executeLastLogin(t.Context(), m); err == nil || len(attempts) != i+1 {
				t.Fatalf("call %d: %d attempts, err %v, want one failed attempt per call", i+1, len(attempts), err)
			}
			if i > 0 {
				if got := attempts[i].Sub(attempts[i-1]); got < waited || got > waited+min(waited/4, 2*time.Second) {
					t.Fatalf("call %d reached the upstream after %s, want %s plus jitter", i+1, got, waited)
				}
			}
			if got := time.Until(lastLoginState(t, m).NextRetryAfter); got != next {
				t.Fatalf("failure %d cooldown = %s, want %s", i+1, got, next)
			}
			waited = next
		}
		<-time.After(time.Minute)
		recovered.Store(true)
		if err := executeLastLogin(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		recovered.Store(false)
		if err := executeLastLogin(t.Context(), m); err == nil || time.Until(lastLoginState(t, m).NextRetryAfter) != 2*time.Second {
			t.Fatalf("success did not reset the next failure to 2s, err %v", err)
		}
	})
}

func TestLastLoginTransientStreamRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		m := lastLoginManager(t, scriptedFailoverExecutor{stream: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			if attempts.Add(1)%2 == 1 {
				return nil, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"}
			}
			return successStreamResult(), nil
		}})
		for range 2 {
			start := time.Now()
			stream, err := m.ExecuteStream(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{Stream: true})
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range stream.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
			if elapsed := time.Since(start); elapsed < time.Second || elapsed > 30*time.Second {
				t.Fatalf("stream recovered after %s, want delayed retry within request budget", elapsed)
			}
		}
		if attempts.Load() != 4 {
			t.Fatalf("got %d attempts, want two transient failures and two successes", attempts.Load())
		}
	})
}

func TestLastLoginKeepsOtherCooldowns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		code    string
		hint    time.Duration
		setting int
		want    time.Duration
	}{
		{name: "healthy sibling", status: 503, want: 2 * time.Second},
		{name: "retry after", status: 520, hint: 42 * time.Second, want: 42 * time.Second},
		{name: "configured", status: 503, setting: 10, want: 10 * time.Second},
		{name: "disabled", status: 503, setting: -1},
		{name: "forced", status: 503, code: ErrorCodeForceCooldown, want: time.Minute},
		{name: "capacity", status: 429, code: ErrorCodeTransientRateLimit, want: time.Minute},
		{name: "quota", status: 429, hint: 2 * time.Minute, want: 2 * time.Minute},
		{name: "forbidden", status: 403, want: 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := lastLoginManager(t, scriptedFailoverExecutor{})
				SetTransientErrorCooldownSeconds(tc.setting)
				if tc.name == "healthy sibling" {
					registerInFlightAuth(t, m, "fallback", "codex", lastLoginModel)
				}
				result := Result{AuthID: "only-login", Provider: "codex", Model: lastLoginModel, Error: &Error{HTTPStatus: tc.status, Code: tc.code, Message: "failure"}}
				if tc.hint > 0 {
					result.RetryAfter = &tc.hint
				}
				m.MarkResult(t.Context(), result)
				login, _ := m.GetByID(result.AuthID)
				state := login.ModelStates[lastLoginModel]
				if state == nil || (tc.want > 0 && time.Until(state.NextRetryAfter) != tc.want) || (tc.want == 0 && !state.NextRetryAfter.IsZero()) {
					t.Fatalf("got %+v, want cooldown %s", state, tc.want)
				}
				if tc.name != "healthy sibling" && tc.want > 0 {
					SetTransientErrorCooldownSeconds(0)
					markLastLoginFailure(m, 503)
					markLastLoginFailure(m, 0)
					after := lastLoginState(t, m)
					if !after.NextRetryAfter.Equal(state.NextRetryAfter) || after.LastError.HTTPStatus != tc.status || after.LastError.Code != tc.code {
						t.Fatalf("late 503 replaced %s cooldown: %v until %v", tc.name, after.LastError, after.NextRetryAfter)
					}
				}
				if tc.name == "healthy sibling" {
					start := time.Now()
					resp, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{})
					if err != nil || string(resp.Payload) != "fallback" || time.Since(start) != 0 {
						t.Fatalf("expected immediate failover, got %s, %v after %s", resp.Payload, err, time.Since(start))
					}
				}
			})
		})
	}
}

func TestLastLoginCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := lastLoginManager(t, scriptedFailoverExecutor{})
		markLastLoginFailure(m, 503)
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		if err := executeLastLogin(ctx, m); err != context.DeadlineExceeded || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("got %v after %s, want deadline exceeded by 500ms", err, time.Since(start))
		}
	})
}

func TestLastLoginRetryReselects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := lastLoginManager(t, scriptedFailoverExecutor{})
		markLastLoginFailure(m, 503)
		done := make(chan error, 1)
		go func() { done <- executeLastLogin(t.Context(), m) }()
		synctest.Wait()
		m.Remove(t.Context(), "only-login")
		registerInFlightAuth(t, m, "replacement", "codex", lastLoginModel)
		if err := <-done; err != nil {
			t.Fatalf("retry did not pick up replacement: %v", err)
		}
	})
}

func TestLastLoginLateFailureLeavesQuotaAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			<-release
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: 503, Message: "late failure"}
		}})
		m.SetRetryConfig(0, 30*time.Second, 0)
		done := make(chan error, 1)
		go func() { done <- executeLastLogin(t.Context(), m) }()
		synctest.Wait()
		quota := quotaResult("only-login", lastLoginModel)
		delay := 45 * time.Second
		quota.RetryAfter = &delay
		m.MarkResult(t.Context(), quota)
		before := lastLoginState(t, m)
		close(release)
		if err := <-done; err == nil {
			t.Fatal("unexpected success")
		}
		after := lastLoginState(t, m)
		if !after.Quota.Exceeded || after.LastError == nil || after.LastError.HTTPStatus != 429 || !after.NextRetryAfter.Equal(before.NextRetryAfter) || !after.Quota.NextRecoverAt.Equal(before.Quota.NextRecoverAt) {
			t.Fatalf("late 503 replaced quota: before %v, after %v (%v)", before.NextRetryAfter, after.NextRetryAfter, after.LastError)
		}
	})
}

func TestLastLoginPooledAlias(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withQuotaCooldownEnabled(t)
		const alias = "route-alias"
		exec := &openAICompatPoolExecutor{id: openAICompatPoolProviderKey, executeErrors: map[string]error{
			"upstream-a": &Error{HTTPStatus: 503, Message: "unavailable"},
			"upstream-b": &Error{HTTPStatus: 503, Message: "unavailable"},
		}}
		m := newOpenAICompatPoolTestManager(t, alias, []internalconfig.OpenAICompatibilityModel{{Name: "upstream-a", Alias: alias}, {Name: "upstream-b", Alias: alias}}, exec)
		m.SetRetryConfig(0, 30*time.Second, 0)
		if _, err := m.Execute(t.Context(), []string{exec.id}, cliproxyexecutor.Request{Model: alias}, cliproxyexecutor.Options{}); err == nil {
			t.Fatal("unexpected successful upstream")
		}
		auth, _ := m.GetByID("pool-auth-" + t.Name())
		for _, upstream := range []string{"upstream-a", "upstream-b"} {
			if state := auth.ModelStates[upstream]; state == nil || time.Until(state.NextRetryAfter) != 2*time.Second {
				t.Fatalf("%s via %s: got %+v, want 2s cooldown", upstream, alias, state)
			}
		}
	})
}

func TestLastLoginMergedState(t *testing.T) {
	for _, status := range []int{503, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := lastLoginManager(t, scriptedFailoverExecutor{})
				markLastLoginFailure(m, status)
				first := lastLoginState(t, m)
				m.mu.Lock()
				m.auths["only-login"].ModelStates[lastLoginModel] = mergeModelState(&ModelState{}, first.Clone()).cloneShallow()
				m.mu.Unlock()
				<-time.After(2 * time.Second)
				m.MarkResult(t.Context(), Result{AuthID: "only-login", Provider: "codex", Model: lastLoginModel,
					StartedAt: first.UpdatedAt.Add(-time.Millisecond), Error: &Error{HTTPStatus: status}})
				m.MarkResult(t.Context(), Result{AuthID: "only-login", Provider: "codex", Model: lastLoginModel,
					StartedAt: first.UpdatedAt.Add(-time.Millisecond), stateOnly: true, Error: &Error{HTTPStatus: status}})
				if got := lastLoginState(t, m).NextRetryAfter; !got.Equal(first.NextRetryAfter) {
					t.Fatalf("merge changed round: got %s, want %s", got, first.NextRetryAfter)
				}
				if login, _ := m.GetByID("only-login"); login.Failed != 2 {
					t.Fatalf("ignored post-expiry failure count = %d, want 2", login.Failed)
				}
				markLastLoginFailure(m, status)
				if got := time.Until(lastLoginState(t, m).NextRetryAfter); got != 5*time.Second {
					t.Fatalf("cooldown after merge = %s, want 5s", got)
				}
			})
		})
	}
}

func TestLastLoginPinnedContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			if attempts.Add(1) == 1 {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: 503, Message: "upstream unavailable"}
			}
			return cliproxyexecutor.Response{Payload: []byte("pinned")}, nil
		}})
		registerInFlightAuth(t, m, "fallback", "codex", lastLoginModel)
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "only-login"}}
		start := time.Now()
		resp, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, opts)
		if err != nil || string(resp.Payload) != "pinned" || time.Since(start) < 2*time.Second || time.Since(start) > 30*time.Second {
			t.Fatalf("pinned continuation got %q, %v after %s, want recovery within budget", resp.Payload, err, time.Since(start))
		}
	})
}

func TestLastLoginSimultaneousLogins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := lastLoginManager(t, scriptedFailoverExecutor{})
		registerInFlightAuth(t, m, "fallback", "codex", lastLoginModel)
		for _, id := range []string{"only-login", "fallback"} {
			go m.MarkResult(t.Context(), Result{AuthID: id, Provider: "codex", Model: lastLoginModel, Error: &Error{HTTPStatus: 503}})
		}
		synctest.Wait()
		other, _ := m.GetByID("fallback")
		a := time.Until(lastLoginState(t, m).NextRetryAfter)
		b := time.Until(other.ModelStates[lastLoginModel].NextRetryAfter)
		if a != 2*time.Second || b != 2*time.Second {
			t.Fatalf("got %s and %s, want 2s cooldowns on both logins", a, b)
		}
	})
}
