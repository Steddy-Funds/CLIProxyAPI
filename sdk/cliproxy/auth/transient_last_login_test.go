package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const lastLoginModel = "gpt-6.3-astra"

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

func TestLastLoginTransientBurst(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, 520} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := lastLoginManager(t, scriptedFailoverExecutor{})
				start := time.Now()
				markLastLoginFailure(m, status)
				const burst = 15
				done := make(chan error, burst)
				for range burst {
					go func() {
						resp, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{})
						if err == nil && string(resp.Payload) != "only-login" {
							err = fmt.Errorf("unexpected login: %q", resp.Payload)
						}
						done <- err
					}()
				}
				var failures int
				var last error
				for range burst {
					if err := <-done; err != nil {
						failures++
						last = err
					}
				}
				if failures != 0 || time.Since(start) > 30*time.Second {
					t.Fatalf("%d/%d calls failed after one %d in %s: %v", failures, burst, status, time.Since(start), last)
				}
			})
		})
	}
}

func TestLastLoginRepeatedTransient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			attempts.Add(1)
			<-time.After(2 * time.Second)
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "still unavailable"}
		}})
		start := time.Now()
		markLastLoginFailure(m, http.StatusServiceUnavailable)
		done := make(chan error, 15)
		for range cap(done) {
			go func() {
				_, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{})
				done <- err
			}()
		}
		for range cap(done) {
			if err := <-done; err == nil {
				t.Fatal("unexpected success during outage")
			}
		}
		if got := attempts.Load(); got != 1 || time.Since(start) < 3*time.Second {
			t.Fatalf("got %d upstream attempts in %s, want one delayed retry", got, time.Since(start))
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
		{name: "healthy sibling", status: 503, want: time.Minute},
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

func TestLastLoginBusyProbeHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		m := lastLoginManager(t, scriptedFailoverExecutor{execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			started <- struct{}{}
			<-release
			return cliproxyexecutor.Response{}, nil
		}})
		markLastLoginFailure(m, 520)
		req := cliproxyexecutor.Request{Model: lastLoginModel}
		probe := make(chan error, 1)
		go func() {
			_, err := m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
			probe <- err
		}()
		<-started
		ctx, cancel := context.WithCancel(t.Context())
		waiting := make(chan error, 1)
		go func() {
			_, err := m.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
			waiting <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(release)
		if err := <-waiting; err != context.Canceled || len(started) != 0 {
			t.Fatalf("canceled waiter returned %v; extra attempts = %d", err, len(started))
		}
		if err := <-probe; err != nil {
			t.Fatalf("canceling another request stopped the probe: %v", err)
		}
	})
}
