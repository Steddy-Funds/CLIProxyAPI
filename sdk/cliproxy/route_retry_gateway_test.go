package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const solToAstra = "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, fallbacks: [{model: gpt-6.3-astra}]}]}\n"

func waitForRouteLogs(t *testing.T, g *gateway, count int) []string {
	t.Helper()
	var waits []string
	eventually(t, "the gateway's wait logs", func() bool {
		waits = waits[:0]
		lines := strings.Split(g.log.String(), "\n")
		for _, line := range lines[:len(lines)-1] {
			if strings.Contains(line, "model cooldown wait") {
				waits = append(waits, line)
			}
		}
		return len(waits) >= count
	}, g.log.String)
	return waits
}

func TestRouteRetryRechecksTheWholeRouteAfterItsFirstPass(t *testing.T) {
	const sol = "gpt-6.2-sol"
	for _, tc := range []struct {
		name, first, last, want string
		stream, again           bool
	}{
		{"first reopens before last", "10", "25", sol, false, false},
		{"last reopens before first", "25", "10", astraModel, true, false},
		{"last is outside the interval", "10", "60", sol, true, false},
		{"second wait changes steps", "10", "16", astraModel, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int64
			g := startCodexThrottleGateway(t, solToAstra, func(w http.ResponseWriter, model string) {
				n := attempts.Add(1)
				if n == 1 || n == 2 {
					if model == sol {
						throttleCodex(w, tc.first)
					} else {
						throttleCodex(w, tc.last)
					}
					return
				}
				if tc.again && n == 3 {
					if model != sol {
						t.Errorf("first retry on %s, want %s", model, sol)
					}
					throttleCodex(w, "60")
					return
				}
				if model != tc.want {
					t.Errorf("served by %s, want %s", model, tc.want)
				}
				serveCodex(w)
			})
			call := codexCalls[1]
			if tc.stream {
				call = codexCalls[0]
			}
			start := time.Now()
			g.mustCall(call.path, "client-agent", call.body, nil)
			elapsed := time.Since(start)
			waits, minimum := 1, 10*time.Second
			if tc.again {
				waits, minimum = 2, 16*time.Second
			}
			if elapsed < minimum || attempts.Load() != int64(waits+2) {
				t.Errorf("served after %s with %d attempts, want at least %s and %d attempts", elapsed, attempts.Load(), minimum, waits+2)
			}
			var steps []string
			for _, line := range waitForRouteLogs(t, g, waits) {
				if !strings.Contains(line, "requested_model="+sol) || !strings.Contains(line, "wait_ms=") || !strings.Contains(line, "outcome=served") {
					t.Errorf("incomplete wait log %q", line)
				}
				if strings.Contains(line, "waited_model="+sol) {
					steps = append(steps, sol)
				} else if strings.Contains(line, "waited_model="+astraModel) {
					steps = append(steps, astraModel)
				} else {
					t.Error("no step in wait log")
				}
			}
			if len(steps) != waits || steps[len(steps)-1] != tc.want || tc.again && steps[0] != sol {
				t.Errorf("logged waits for %v, want %d waits ending on %s", steps, waits, tc.want)
			}
			t.Logf("%d attempts in %s, waited for %v", attempts.Load(), elapsed, steps)
		})
	}
}

func TestRouteRetryKeepsTheLastProviderRefusalWhenAllRoundsFail(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int64
	g := startCodexThrottleGateway(t, solToAstra, func(w http.ResponseWriter, model string) {
		n := attempts.Add(1)
		if model == astraModel {
			throttleCodex(w, "60")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"route_rate_limit_exceeded","message":"refusal %d"}}`, n)
	})
	call := codexCalls[1]
	code, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil)
	if code != http.StatusTooManyRequests || !strings.Contains(body, "refusal 5") || attempts.Load() != 5 {
		t.Errorf("want the final provider refusal after three retries, got %d %s, %d attempts", code, body, attempts.Load())
	}
	if logs := waitForRouteLogs(t, g, 3); len(logs) != 3 || strings.Count(strings.Join(logs, "\n"), "outcome=refused") != 3 {
		t.Error("expected one refusal log per wait")
	}
}

func TestGoogleQuotaWithOnlyAnAbsoluteReset(t *testing.T) {
	const model = "gemini-4-neon-high"
	until := func(opens time.Time) string {
		return fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", fmt.Sprintf(`,"quotaResetTimeStamp":%q`, opens.UTC().Format(time.RFC3339Nano)), "")
	}
	t.Run("Codex", func(t *testing.T) {
		t.Parallel()
		g := startGoogleGateway(t, noRoutes, until)
		g.checkCodexPaths("Antigravity", []pathCall{onGoogle(codexCalls[0]), onGoogle(codexCalls[1])})
		frame := turn(t, g.websocket("/v1/responses", "client-agent"), onGoogle(pathCall{body: websocketTurn}).body)
		g.checkUsedUpOnCodex("Antigravity", frame.Get("headers.Retry-After").String(), frame.Get("error"))
		if g.calls.Load() != 1 {
			t.Errorf("%d attempts reached Google", g.calls.Load())
		}
	})
	t.Run("agy", func(t *testing.T) {
		t.Parallel()
		g := startGoogleGateway(t, fromVariantToLow, until)
		calls := onGeminiPaths(model)
		if first := g.refusedAs(agyUserAgent, calls[0]); first.status != http.StatusTooManyRequests {
			t.Fatal(first)
		}
		g.checkOnlyAgyIsTold(http.StatusTooManyRequests, g.usedUp("Antigravity", "antigravity", model), calls)
		if g.calls.Load() != 2 {
			t.Errorf("%d attempts reached Google, want one per variant", g.calls.Load())
		}
	})
}

func TestUnsignedLateGoogleEffortWithNoRoute(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
		want          int
	}{
		{"used up for an hour", fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", "", retryIn(time.Hour)), http.StatusTooManyRequests},
		{"used up for 15 seconds", fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", "", retryIn(15*time.Second)), http.StatusTooManyRequests},
		{"brief pause", googleThrottle, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ready atomic.Bool
			g := startNeonGateway(t, liveRetry, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
				if !ready.Load() {
					ready.Store(model == neonHigh)
					serveGoogle(w, r)
					return
				}
				if model != neonHigh {
					t.Errorf("attempt %d requested %s, got %s", n, neonHigh, model)
				}
				if n == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, tc.refusal)
					return
				}
				serveGoogle(w, r)
			}, func(files gatewayFiles) {
				files.edit(t, "oauth: {auth-dir: ", "oauth: {model-alias: {antigravity: [{name: gemini-4-neon-xhigh, alias: gemini-4-neon, fork: true}]}, auth-dir: ")
			})
			first := neonConversationTurn(false, 1, false)
			eventually(t, "HIGH resolves through the published catalog", func() bool {
				return g.refusedAs(agyUserAgent, first).status == http.StatusOK && ready.Load()
			}, g.log.String)
			g.calls.Store(0)
			firstDone := make(chan int, 1)
			go func() { firstDone <- g.refusedAs(agyUserAgent, first).status }()
			eventually(t, "the high refusal", func() bool {
				return strings.Contains(g.log.String(), "upstream execution failed: provider=antigravity")
			}, g.log.String)
			start := time.Now()
			second := g.refusedAs(agyUserAgent, neonConversationTurn(false, 2, false))
			elapsed := time.Since(start)
			if second.status != tc.want || elapsed >= 8*time.Second {
				t.Errorf("after %s got %d, want %d without a fresh 429 wait", elapsed, second.status, tc.want)
			}
			if got := <-firstDone; got != tc.want {
				t.Errorf("first status %d", got)
			}
			if tc.want == http.StatusTooManyRequests && g.calls.Load() != 1 {
				t.Errorf("%d calls reached Google", g.calls.Load())
			}
			t.Logf("second call took %s", elapsed)
		})
	}
}

func TestRouteRetryReportsQuotaThatRunsOutWhileWaiting(t *testing.T) {
	for i, call := range onAnotherModel(codexCalls[:2], astraModel) {
		t.Run(fmt.Sprintf("stream=%t", i == 0), func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int64
			fake := &fakeProviders{opensAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second)}
			g := noLoginGateway{startCodexThrottleGateway(t, astraRoute, func(w http.ResponseWriter, _ string) {
				if attempts.Add(1) == 1 {
					throttleCodex(w, "10")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fake.sayTheLimitIsUsedUp(w, false)
			}), fake}
			first := make(chan int, 1)
			go func() {
				code, _ := g.call(http.MethodPost, call.path, "client-product", call.body, nil)
				first <- code
			}()
			eventually(t, "the first refusal", func() bool { return strings.Contains(g.log.String(), "route_rate_limit_exceeded") }, g.log.String)
			code, headers, body := g.answer(call.path, "client-agent", call.body)
			if earlier := <-first; earlier != 429 || code != 429 || body.Get("error.type").String() != usageLimitReached || headers.Get("Retry-After") == "" {
				t.Errorf("first status %d, waiting caller got %d %s, Retry-After %q", earlier, code, body.Raw, headers.Get("Retry-After"))
			}
			if !g.emptyOn("codex", astraModel) {
				t.Errorf("missing empty quota: %s", g.used("agent").Get("last_refused").Raw)
			}
			if attempts.Load() != 2 {
				t.Errorf("%d upstream calls, want 2", attempts.Load())
			}
		})
	}
}
