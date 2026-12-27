package cliproxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBareGoogleRefusalIsLocalToOneRequest(t *testing.T) {
	calls := slices.Concat(messagesCalls[:2], codexCalls[:2], otherCalls[:2], onGeminiPaths(neonHigh)[:2])
	for _, call := range onAnotherModel(calls, neonHigh) {
		call.body = strings.Replace(call.body, "house-model", neonHigh, 1)
		t.Run(call.path, func(t *testing.T) {
			t.Parallel()
			g := startNeonGateway(t, noRoutes, func(w http.ResponseWriter, r *http.Request, model string, _ int64) {
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte("refused-case")) {
					refuseGoogleRequest(w)
					return
				}
				serveGoogle(w, r)
			})
			ask := func(session, body string) (int, string) {
				return g.call(http.MethodPost, call.path, "client-agent", body, map[string]string{"X-Session-ID": session})
			}
			refused := strings.Replace(call.body, `"hi"`, `"refused-case"`, 1)
			if code, body := ask("first", refused); code != http.StatusTooManyRequests || !strings.Contains(body, "Resource has been exhausted") {
				t.Fatalf("first call got %d %s", code, body)
			}
			const others = 20
			var group sync.WaitGroup
			var answered atomic.Int64
			for i := range others {
				group.Go(func() {
					if code, body := ask(fmt.Sprintf("other-%d", i), call.body); code == http.StatusOK && strings.Contains(body, "hello") {
						answered.Add(1)
					}
				})
			}
			group.Wait()
			if code, body := ask("", call.body); code != http.StatusOK || !strings.Contains(body, "hello") {
				t.Errorf("later call without a session got %d %s", code, body)
			}
			if answered.Load() != others || g.calls.Load() != others+2 {
				t.Errorf("%d of %d other conversations served, %d attempts reached Google", answered.Load(), others, g.calls.Load())
			}
		})
	}
}

func TestBareGoogleRefusalDoesNotHideANamedQuota(t *testing.T) {
	t.Parallel()
	g := startNeonGateway(t, noRoutes, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
		if n == 1 {
			refuseGoogleRequest(w)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, googleIsUsedUpUntil(time.Now().Add(time.Hour)))
	}, func(files gatewayFiles) {
		files.edit(t, "key-budgets:", "observability: {usage: {history: {enabled: true, dir: "+files.dir+"/history}}}\nkey-budgets:")
	})
	eventually(t, "the Google login appears in budgets", func() bool {
		return g.provider("antigravity").Get("logins.0.enabled").Bool()
	}, g.log.String)
	call := onGeminiPaths(neonHigh)[0]
	ask := func(session string) string {
		t.Helper()
		code, body := g.call(http.MethodPost, call.path, "client-agent", call.body, map[string]string{"X-Session-ID": session})
		if code != http.StatusTooManyRequests {
			t.Fatalf("got %d %s", code, body)
		}
		return body
	}
	if first := ask(""); !strings.Contains(first, "Resource has been exhausted") {
		t.Fatal(first)
	}
	if used := g.used("agent"); !used.Exists() || len(used.Get("last_refused").Array()) != 0 {
		t.Errorf("key after bare refusal: %s", used.Raw)
	}
	if provider := g.provider("antigravity"); provider.Get("week.used_up_until").Raw != "null" || provider.Get("logins.0.provider_hold").Raw != "null" || !provider.Get("logins.0.enabled").Bool() {
		t.Errorf("provider after bare refusal: %s", provider.Raw)
	}
	if second := ask("second"); !strings.Contains(second, "QUOTA_EXHAUSTED") || g.calls.Load() != 2 {
		t.Fatalf("second call got %s, %d calls reached Google", second, g.calls.Load())
	}
	if third := ask("third"); !strings.Contains(third, "model_cooldown") || g.calls.Load() != 2 {
		t.Fatalf("third call got %s, %d calls reached Google", third, g.calls.Load())
	}
}

func TestBareGoogleRefusalsRetryIndependently(t *testing.T) {
	t.Parallel()
	var first, second atomic.Int64
	g := startNeonGateway(t, liveRetry, func(w http.ResponseWriter, r *http.Request, model string, _ int64) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("refused-one")) {
			first.Add(1)
		} else {
			second.Add(1)
		}
		refuseGoogleRequest(w)
	})
	call := onGeminiPaths(neonHigh)[0]
	var group sync.WaitGroup
	for _, session := range []string{"refused-one", "refused-two"} {
		group.Go(func() {
			start := time.Now()
			body := strings.Replace(call.body, `"hi"`, fmt.Sprintf("%q", session), 1)
			code, reply := g.call(http.MethodPost, call.path, "client-agent", body, map[string]string{"X-Session-ID": session})
			if code != http.StatusTooManyRequests || !strings.Contains(reply, "Resource has been exhausted") || time.Since(start) < 30*time.Second {
				t.Errorf("%s after %s: %d %s", session, time.Since(start), code, reply)
			}
		})
		if session == "refused-one" {
			eventually(t, "first refusal", func() bool {
				return strings.Contains(g.log.String(), "upstream execution failed: provider=antigravity")
			}, g.log.String)
		}
	}
	group.Wait()
	if first.Load() != 4 || second.Load() != 4 {
		t.Errorf("want four attempts each, got %d and %d", first.Load(), second.Load())
	}
}

func TestBareGoogleRefusalFallsBackUnlessTheTurnIsSigned(t *testing.T) {
	for _, messages := range []bool{false, true} {
		t.Run(fmt.Sprintf("messages=%t", messages), func(t *testing.T) {
			t.Parallel()
			g := startNeonConversationGateway(t, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
				if n == 2 || n == 3 {
					refuseGoogleRequest(w)
					return
				}
				serveGoogle(w, r)
			})
			ask := func(session string, turn int) {
				call := neonConversationTurn(messages, turn, turn > 1)
				g.mustCall(call.path, "client-agent", call.body, map[string]string{"X-Session-ID": session})
			}
			ask("signed", 1)
			start := time.Now()
			ask("fallback", 1)
			if g.calls.Load() != 2 || time.Since(start) >= 10*time.Second {
				t.Fatalf("expected immediate fallback, got %d Google calls after %s", g.calls.Load(), time.Since(start))
			}
			signed := make(chan time.Duration, 1)
			go func() {
				start := time.Now()
				ask("signed", 2)
				signed <- time.Since(start)
			}()
			eventually(t, "signed turn refused by Google", func() bool {
				return strings.Count(g.log.String(), "upstream execution failed: provider=antigravity") >= 2
			}, g.log.String)
			var others sync.WaitGroup
			for i := range 20 {
				others.Go(func() { ask(fmt.Sprintf("free-%d", i), 1) })
			}
			others.Wait()
			if calls := g.calls.Load(); calls != 23 {
				t.Errorf("while the signed turn waited, %d of 20 other calls reached Google", calls-3)
			}
			if elapsed := <-signed; elapsed < 10*time.Second || g.calls.Load() != 24 {
				t.Errorf("signed turn took %s, %d calls reached Google", elapsed, g.calls.Load())
			}
			ask("later", 1)
			if calls := g.calls.Load(); calls != 25 || strings.Count(g.log.String(), "served_model=gpt-6.3-astra") != 1 {
				t.Errorf("want 25 Google calls and one fallback, got %d Google calls and %d fallbacks", calls, strings.Count(g.log.String(), "served_model=gpt-6.3-astra"))
			}
		})
	}
}
