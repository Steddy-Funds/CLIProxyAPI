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
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "still unavailable"}
		}})
		start := time.Now()
		markLastLoginFailure(m, http.StatusServiceUnavailable)
		for range 15 {
			if _, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{}); err == nil {
				t.Fatal("unexpected success during outage")
			}
		}
		if got := attempts.Load(); got != 1 || time.Since(start) < time.Second {
			t.Fatalf("got %d upstream attempts in %s, want one delayed retry", got, time.Since(start))
		}
	})
}
