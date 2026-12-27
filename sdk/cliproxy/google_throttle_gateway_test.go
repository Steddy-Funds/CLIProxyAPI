package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	neonHigh       = googleModel + "-high"
	neonXHigh      = googleModel + "-xhigh"
	googleThrottle = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`
	googleAnswer   = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"gemini-4-neon"}}`
	liveRetry      = "routing:\n  retry: {request-retry: 3, max-retry-interval: 30}\n"
)

func startNeonGateway(t *testing.T, routing string, generate func(http.ResponseWriter, *http.Request, string, int64)) googleGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	models := strings.Replace(googleModels, `"models":{`, `"models":{"gemini-4-neon-xhigh":{"displayName":"Gemini 4 Neon (XHigh)","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true},`, 1)
	calls := &atomic.Int64{}
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "enerateContent"):
			body, _ := io.ReadAll(r.Body)
			generate(w, r, ojson.GetBytes(body, "model").String(), calls.Add(1))
		case strings.HasSuffix(r.URL.Path, ":fetchAvailableModels"):
			_, _ = io.WriteString(w, models)
		default:
			_, _ = io.WriteString(w, "{}")
		}
	}
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.edit(t, noRoutes, routing)
	files.addLogin(t, "antigravity", "test@example.com", fake.proxyURL, false)
	files.setInLogin(t, "antigravity-test@example.com.json", "project_id", "made-up-project")
	return googleGateway{noLoginGateway{files.startServing(t, neonHigh, neonXHigh), fake}, calls}
}

func throttleGoogle(w http.ResponseWriter) {
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, googleThrottle)
}

func serveGoogle(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", googleAnswer)
		return
	}
	_, _ = io.WriteString(w, googleAnswer)
}

func checkGoogleCooldown(t *testing.T, got refusedCall, model string, maxSeconds int) time.Duration {
	t.Helper()
	seconds, err := strconv.Atoi(got.retryAfter)
	body := ojson.Get(got.whole, "error")
	if err != nil || seconds < 1 || seconds > maxSeconds || got.status != http.StatusTooManyRequests ||
		!strings.HasPrefix(got.message, coolingDown+model+" are cooling down") || body.Get("code").String() != "model_cooldown" ||
		body.Get("reset_seconds").Int() != int64(seconds) || body.Get("reset_time").String() == "" {
		t.Errorf("want a cooldown of 1..%ds for %s, got %+v", maxSeconds, model, got)
	}
	return time.Duration(seconds) * time.Second
}

func TestGoogleThrottleRecoversWhileAnotherEffortKeepsServing(t *testing.T) {
	t.Parallel()
	var ready atomic.Bool
	var xhighCalls atomic.Int64
	g := startNeonGateway(t, noRoutes, func(w http.ResponseWriter, r *http.Request, model string, _ int64) {
		if ready.Load() || model == neonXHigh && xhighCalls.Add(1)%2 == 0 {
			serveGoogle(w, r)
			return
		}
		throttleGoogle(w)
	})
	high, xhigh := onGeminiPaths(neonHigh)[0], onGeminiPaths(neonXHigh)[0]
	for round := 1; round <= 8; round++ {
		for _, call := range []pathCall{high, xhigh} {
			got := g.refusedAs(agyUserAgent, call)
			if got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") {
				t.Fatalf("round %d %s: %+v", round, call.path, got)
			}
		}
		wait := checkGoogleCooldown(t, g.refusedAs(agyUserAgent, high), neonHigh, 30)
		t.Logf("round %d high paused for %s", round, wait)
		if wait <= 0 || wait > time.Minute {
			t.FailNow()
		}
		opens := time.Now().Add(wait)
		<-time.After(time.Second)
		if got := g.refusedAs(agyUserAgent, xhigh); got.status != http.StatusOK || !strings.Contains(got.whole, "hello") {
			t.Fatalf("xhigh in round %d: %+v", round, got)
		}
		if round == 8 {
			ready.Store(true)
		}
		if wait > 2*time.Second {
			checkGoogleCooldown(t, g.refusedAs(agyUserAgent, high), neonHigh, 30)
		}
		<-time.After(time.Until(opens))
	}
	if got := g.refusedAs(agyUserAgent, high); got.status != http.StatusOK || !strings.Contains(got.whole, "hello") {
		t.Fatalf("after recovery: %+v", got)
	}
	if refused := g.used("agent").Get("last_refused"); len(refused.Array()) != 0 {
		t.Errorf("bare throttles listed as %s", refused.Raw)
	}
}

func waitOutFirstThrottle(t *testing.T, g googleGateway) {
	t.Helper()
	call := onGeminiPaths(neonHigh)[0]
	if got := g.refusedAs(agyUserAgent, call); got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") {
		t.Fatalf("first refusal: %+v", got)
	}
	<-time.After(checkGoogleCooldown(t, g.refusedAs(agyUserAgent, call), neonHigh, 1))
}

func TestGoogleThrottleCountsOneFailureForABurstAtExpiry(t *testing.T) {
	t.Parallel()
	const callers = 20
	reached := make(chan struct{}, callers)
	release := make(chan struct{})
	g := startNeonGateway(t, noRoutes, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
		if model == neonXHigh {
			serveGoogle(w, r)
			return
		}
		if n > 1 {
			reached <- struct{}{}
			<-release
		}
		throttleGoogle(w)
	})
	waitOutFirstThrottle(t, g)
	switched := onGeminiPaths(googleModel)[0]
	switched.body = `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	replies := make(chan refusedCall, callers)
	for i := range callers {
		call := onGeminiPaths(neonHigh)[0]
		if i%2 == 1 {
			call = switched
		}
		go func() { replies <- g.refusedAs(agyUserAgent, call) }()
	}
	sent := 0
	deadline := time.After(4 * time.Second)
	for range callers {
		select {
		case <-reached:
			sent++
		case reply := <-replies:
			checkGoogleCooldown(t, reply, neonHigh, 2)
		case <-deadline:
			close(release)
			t.Fatal("callers held inside the gateway")
		}
	}
	if got := g.refusedAs(agyUserAgent, onGeminiPaths(neonXHigh)[0]); got.status != http.StatusOK {
		t.Errorf("xhigh blocked by a high retry: %+v", got)
	}
	close(release)
	for range sent {
		if got := <-replies; got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") {
			t.Errorf("upstream refusal: %+v", got)
		}
	}
	t.Logf("%d of %d callers reached Google before its first answer", sent, callers)
	if sent == 0 {
		t.Fatal("no call reached Google at expiry")
	}
	checkGoogleCooldown(t, g.refusedAs(agyUserAgent, onGeminiPaths(neonHigh)[0]), neonHigh, 2)
}

func TestGoogleThrottleWithGatewayRetries(t *testing.T) {
	t.Parallel()
	for _, call := range onGeminiPaths(neonHigh)[:2] {
		for _, callers := range []int{1, 20} {
			t.Run(fmt.Sprintf("%s/%d", call.path, callers), func(t *testing.T) {
				t.Parallel()
				first := make(chan time.Time, 1)
				g := startNeonGateway(t, liveRetry, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
					if n == 1 {
						throttleGoogle(w)
						first <- time.Now()
						return
					}
					serveGoogle(w, r)
				})
				replies := make(chan refusedCall, callers+1)
				send := func() { replies <- g.refusedAs(agyUserAgent, call) }
				go send()
				var start time.Time
				select {
				case start = <-first:
				case <-time.After(5 * time.Second):
					t.Fatal("first call missed Google")
				}
				eventually(t, "Google's first refusal", func() bool {
					return strings.Contains(g.log.String(), "upstream execution failed: provider=antigravity")
				}, g.log.String)
				for range callers {
					go send()
				}
				deadline := time.After(35 * time.Second)
				for range callers + 1 {
					select {
					case got := <-replies:
						if got.status != http.StatusOK || !strings.Contains(got.whole, "hello") {
							t.Errorf("after %s: %+v", time.Since(start), got)
						}
					case <-deadline:
						t.Fatalf("only %d calls reached Google", g.calls.Load())
					}
				}
				t.Logf("%d waiting callers and the original call finished in %s, %d attempts reached Google", callers, time.Since(start), g.calls.Load())
				if got := g.calls.Load(); got != int64(callers+2) {
					t.Errorf("%d attempts, want %d", got, callers+2)
				}
			})
		}
	}
}

func TestGoogleThrottleHonorsGooglesOwnTime(t *testing.T) {
	t.Parallel()
	for name, refusal := range map[string]string{
		"retryDelay":      fmt.Sprintf(googleRefusal, "Try later", "RATE_LIMIT_EXCEEDED", "", retryIn(90*time.Second)),
		"quotaResetDelay": fmt.Sprintf(googleRefusal, "Try later", "RATE_LIMIT_EXCEEDED", `,"quotaResetDelay":"90s"`, ""),
		"capacity":        fmt.Sprintf(googleRefusal, "No capacity available", "MODEL_CAPACITY_EXHAUSTED", "", retryIn(90*time.Second)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startGoogleGateway(t, noRoutes, func(time.Time) string { return refusal })
			call := onGeminiPaths(neonHigh)[0]
			if got := g.refusedAs(agyUserAgent, call); got.status != http.StatusTooManyRequests {
				t.Fatalf("first refusal: %+v", got)
			}
			wait := checkGoogleCooldown(t, g.refusedAs(agyUserAgent, call), neonHigh, 90)
			if wait < 85*time.Second || g.calls.Load() != 1 {
				t.Errorf("wait %s, %d upstream calls", wait, g.calls.Load())
			}
		})
	}
}

func TestGoogleThrottleKeepsTheFallbackRoute(t *testing.T) {
	t.Parallel()
	g := startGoogleGateway(t, googleIsTheRoute, func(time.Time) string { return googleThrottle })
	call := onGoogle(codexCalls[0])
	for range 2 {
		if status, body := g.call(http.MethodPost, call.path, "client-long", call.body, nil); status != http.StatusOK {
			t.Errorf("%d %s", status, body)
		}
	}
	if calls := g.calls.Load(); calls != 1 {
		t.Errorf("%d calls reached Google", calls)
	}
}
