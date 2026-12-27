package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	codexRouteRefusal = `{"detail":"Rate limit exceeded","error":{"code":"route_rate_limit_exceeded","message":"Rate limit exceeded"}}`
	astraModel        = "gpt-6.3-astra"
	astraRoute        = "model-routing: {enabled: true, routes: [{model: gpt-6.3-astra, fallbacks: []}]}\n"
)

func startCodexThrottleGateway(t *testing.T, routing string, respond func(http.ResponseWriter, string)) *gateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			fake.answer(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		respond(w, ojson.GetBytes(body, "model").String())
	}
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.edit(t, strings.Replace(codexKeysPart, "UPSTREAM", upstream, 1), "")
	files.edit(t, noRoutes, routing+liveRetry)
	files.addLogin(t, "codex", "test@example.com", fake.proxyURL, false)
	return files.startServing(t, astraModel, "gpt-6.2-sol", "claude-opus-5-5")
}

func throttleCodex(w http.ResponseWriter, after string) {
	w.Header().Set("Content-Type", "application/json")
	if after != "" {
		w.Header().Set("Retry-After", after)
	}
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, codexRouteRefusal)
}

func serveCodex(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, codexStream)
}

func TestCodexThrottleOnARouteWithNoFallback(t *testing.T) {
	calls := onAnotherModel(codexCalls[:2], astraModel)
	for name, call := range map[string]pathCall{
		"responses": calls[1],
		"stream":    calls[0],
		"websocket": {"/v1/responses", strings.Replace(websocketTurn, "gpt-6.2-sol", astraModel, 1)},
		"chat":      onAnotherModel(otherCalls[2:3], astraModel)[0],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int64
			g := startCodexThrottleGateway(t, astraRoute, func(w http.ResponseWriter, model string) {
				if attempts.Add(1) == 1 {
					throttleCodex(w, "")
					return
				}
				serveCodex(w)
			})
			first := make(chan int, 1)
			go func() {
				code, _ := g.call(http.MethodPost, calls[1].path, "client-agent", calls[1].body, nil)
				first <- code
			}()
			eventually(t, "the first refusal", func() bool {
				return strings.Contains(g.log.String(), "route_rate_limit_exceeded")
			}, g.log.String)
			start := time.Now()
			if name == "websocket" {
				answer := turn(t, g.websocket(call.path, "client-agent"), call.body)
				if answer.Get("type").String() != "response.completed" {
					t.Fatalf("after %s: %s", time.Since(start), answer.Raw)
				}
			} else {
				g.mustCall(call.path, "client-agent", call.body, nil)
			}
			t.Logf("second call took %s", time.Since(start))
			if code := <-first; code != http.StatusOK || attempts.Load() != 3 {
				t.Errorf("first caller got %d, %d upstream attempts, want 200 and 3 attempts", code, attempts.Load())
			}
		})
	}
}

func TestCodexThrottleWaitsForTheFirstStepToOpen(t *testing.T) {
	const sol = "gpt-6.2-sol"
	const routes = "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, fallbacks: [{model: gpt-6.3-astra}]}, {model: gpt-6.3-astra, fallbacks: []}]}\n"
	for _, tc := range []struct {
		name, prime, first, last, want string
	}{
		{"last step already paused", astraModel, "60", "10", astraModel},
		{"both paused and the first opens sooner", sol, "10", "25", sol},
		{"both paused and the last opens sooner", sol, "25", "10", astraModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int64
			g := startCodexThrottleGateway(t, routes, func(w http.ResponseWriter, model string) {
				if attempts.Add(1) <= 2 {
					if model == sol {
						throttleCodex(w, tc.first)
					} else {
						throttleCodex(w, tc.last)
					}
					return
				}
				if model != tc.want {
					t.Errorf("served by %s, want %s", model, tc.want)
				}
				serveCodex(w)
			})
			call := codexCalls[1]
			prime := onAnotherModel([]pathCall{call}, tc.prime)[0]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+g.address+prime.path, strings.NewReader(prime.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer client-agent")
			req.Header.Set("Content-Type", "application/json")
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				response, err := http.DefaultClient.Do(req)
				if response != nil {
					_ = response.Body.Close()
				}
				done <- err
			}()
			want := int64(1)
			if tc.prime == sol {
				want = 2
			}
			eventually(t, "the last step refused the call", func() bool {
				return attempts.Load() >= want && strings.Count(g.log.String(), "upstream execution failed: provider=codex") >= int(want)
			}, g.log.String)
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("first caller stopped before it hung up: %v", err)
			}
			g.mustCall(call.path, "client-agent", call.body, nil)
			if attempts.Load() != 3 || time.Since(start) < 10*time.Second {
				t.Errorf("after %s, %d attempts, want two refusals and one success after the pause", time.Since(start), attempts.Load())
			}
		})
	}
}

func TestCodexThrottleTakesAnAvailableFallbackAtOnce(t *testing.T) {
	t.Parallel()
	const route = "model-routing: {enabled: true, routes: [{model: gpt-6.3-astra, fallbacks: [{model: claude-opus-5-5}]}]}\n"
	var attempts atomic.Int64
	g := startCodexThrottleGateway(t, route, func(w http.ResponseWriter, model string) {
		attempts.Add(1)
		throttleCodex(w, "30")
	})
	call := onAnotherModel(codexCalls[:2], astraModel)[1]
	for range 2 {
		g.mustCall(call.path, "client-agent", call.body, nil)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("%d Codex attempts, want 1", got)
	}
}

func TestCodexThrottleDoesNotRetryAUsedUpLogin(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int64
	limit := &fakeProviders{opensAt: time.Now().Add(time.Hour).Truncate(time.Second)}
	g := startCodexThrottleGateway(t, astraRoute, func(w http.ResponseWriter, model string) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		limit.sayTheLimitIsUsedUp(w, false)
	})
	calls := onAnotherModel(codexCalls[:2], astraModel)
	status, _, body := g.answer(calls[0].path, "client-agent", calls[0].body)
	if status != http.StatusTooManyRequests || body.Get("error.type").String() != usageLimitReached || body.Get("error.resets_at").Int() != limit.opensAt.Unix() {
		t.Fatalf("want Codex's own refusal, got %d %s", status, body.Raw)
	}
	noLoginGateway{g, limit}.checkCodexPaths("Codex", calls)
	if got := attempts.Load(); got != 1 {
		t.Errorf("%d Codex attempts, want 1", got)
	}
}
