package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func runBareGoogleRequest(ctx context.Context, m *Manager, model, path string) error {
	req := cliproxyexecutor.Request{Model: model}
	providers := []string{"antigravity"}
	switch path {
	case "count":
		_, err := m.ExecuteCount(ctx, providers, req, cliproxyexecutor.Options{})
		return err
	case "stream":
		stream, err := m.ExecuteStream(ctx, providers, req, cliproxyexecutor.Options{Stream: true})
		if stream != nil {
			for chunk := range stream.Chunks {
				if chunk.Err != nil {
					err = chunk.Err
				}
			}
		}
		return err
	default:
		_, err := m.Execute(ctx, providers, req, cliproxyexecutor.Options{})
		return err
	}
}

func TestBareGoogleRetryUsesOtherLoginsFirst(t *testing.T) {
	const model = "gemini-4-neon-high"
	for _, path := range []string{"execute", "stream", "count"} {
		for _, limit := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/limit=%d", path, limit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newModelRouteTest(t, model, "gpt-fallback")
					r.manager.SetRetryConfig(3, 30*time.Second, limit)
					r.login("fallback", "codex", "gpt-fallback")
					var want []string
					for _, id := range []string{"first", "second", "third"} {
						r.login(id, "antigravity", model)
						want = append(want, id+"@"+model)
						if id != "third" {
							r.fail[id] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}
						}
					}
					start := time.Now()
					if err := runBareGoogleRequest(t.Context(), r.manager, model, path); err != nil || time.Since(start) != 0 {
						t.Errorf("want immediate success, got %v after %s", err, time.Since(start))
					}
					r.wantCalls(want...)
					delete(r.fail, "first")
					if err := runBareGoogleRequest(t.Context(), r.manager, model, path); err != nil {
						t.Fatal(err)
					}
					r.wantCalls("first@" + model)
				})
			})
		}
	}
}

func TestBareGoogleRetryWaitsOnlyAfterAllLoginsRefuse(t *testing.T) {
	const model = "gemini-4-neon-high"
	for _, path := range []string{"execute", "stream", "count"} {
		for _, fallback := range []bool{false, true} {
			if path == "count" && fallback {
				continue
			}
			t.Run(fmt.Sprintf("%s/fallback=%t", path, fallback), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newModelRouteTest(t, model, "gpt-fallback")
					r.manager.SetRetryConfig(3, 30*time.Second, 1)
					if fallback {
						r.login("fallback", "codex", "gpt-fallback")
					}
					for _, id := range []string{"first", "second"} {
						r.login(id, "antigravity", model)
						r.fail[id] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}
					}
					start := time.Now()
					err := runBareGoogleRequest(t.Context(), r.manager, model, path)
					elapsed := time.Since(start)
					if fallback {
						if err != nil || elapsed != 0 {
							t.Errorf("want immediate fallback, got %v after %s", err, elapsed)
						}
						r.wantCalls("first@"+model, "second@"+model, "fallback@gpt-fallback")
						return
					}
					if statusCodeFromError(err) != http.StatusTooManyRequests || elapsed < minQuotaCooldownFloor || elapsed >= 2*minQuotaCooldownFloor {
						t.Errorf("want one minimum wait and Google's refusal, got %v after %s", err, elapsed)
					}
					r.wantCalls("first@"+model, "second@"+model, "first@"+model, "second@"+model)
				})
			})
		}
	}
}

func TestBareGoogleRetryIgnoresAnOldTransientLimit(t *testing.T) {
	const model = "gemini-4-neon-high"
	for _, where := range []string{"login", "model"} {
		t.Run(where, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModelRouteTest(t, model)
				r.manager.SetRetryConfig(1, 30*time.Second, 1)
				login := &Auth{ID: "first", Provider: "antigravity", Status: StatusActive}
				old := &Error{HTTPStatus: http.StatusTooManyRequests, Code: ErrorCodeTransientRateLimit}
				if where == "model" {
					login.ModelStates = map[string]*ModelState{model: {LastError: old}}
				} else {
					login.LastError = old
				}
				r.add(login, model)
				r.fail[login.ID] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}
				start := time.Now()
				err := runBareGoogleRequest(t.Context(), r.manager, model, "execute")
				if statusCodeFromError(err) != http.StatusTooManyRequests || time.Since(start) < minQuotaCooldownFloor {
					t.Errorf("want the minimum wait before a retry, got %v after %s", err, time.Since(start))
				}
				r.wantCalls("first@"+model, "first@"+model)
			})
		})
	}
}

func TestBareGoogleRetryWaitsAfterAnExhaustedHomeRound(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	m.SetRetryConfig(1, 30*time.Second, 0)
	err := markUpstreamExecutionAttemptWithProvider(&Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}, "antigravity")
	exhausted := markHomeRetryRoundExhausted(err, nil, false)
	for _, limit := range []time.Duration{time.Second, 30 * time.Second} {
		wait, retry := m.shouldRetryAfterError(exhausted, 0, []string{"antigravity"}, "model", limit)
		if retry != (limit >= minQuotaCooldownFloor) || retry && wait != minQuotaCooldownFloor || !retry && wait != 0 {
			t.Errorf("limit %s got %s, retry %t", limit, wait, retry)
		}
	}
}

type bareGoogleDispatcher struct {
	repeatedHomeAuthDispatcher
}

func (*bareGoogleDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return []byte(`{"auth":{"id":"one","provider":"antigravity","status":"active"}}`), nil
}

func TestBareGoogleRetryHomeDispatch(t *testing.T) {
	const model = "gemini-4-neon-high"
	for _, path := range []string{"execute", "stream", "count"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModelRouteTest(t, model)
				r.manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
				r.manager.SetRetryConfig(1, 30*time.Second, 0)
				r.manager.PublishHomeDispatch(&bareGoogleDispatcher{}, executionregistry.New(), 1)
				r.manager.RegisterExecutor(&modelRouteTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "antigravity"}, test: r})
				r.fail["one"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}
				start := time.Now()
				err := runBareGoogleRequest(t.Context(), r.manager, model, path)
				if statusCodeFromError(err) != http.StatusTooManyRequests || time.Since(start) < minQuotaCooldownFloor {
					t.Errorf("Home returned %v after %s", err, time.Since(start))
				}
				r.wantCalls("one@"+model, "one@"+model)
			})
		})
	}
}

func TestBareGoogleRetryRespectsAPinnedLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "gemini-4-neon-high"
		r := newModelRouteTest(t, model)
		r.manager.SetRetryConfig(1, 30*time.Second, 1)
		r.login("first", "antigravity", model)
		r.login("other", "antigravity", model)
		r.fail["first"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "first"}}
		start := time.Now()
		_, err := r.manager.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, opts)
		if statusCodeFromError(err) != http.StatusTooManyRequests || time.Since(start) < minQuotaCooldownFloor {
			t.Errorf("pinned request returned %v after %s", err, time.Since(start))
		}
		r.wantCalls("first@"+model, "first@"+model)
	})
}
