package cliproxy

import (
	"bytes"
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

func startNeonGateway(t *testing.T, routing string, generate func(http.ResponseWriter, *http.Request, string, int64), configure ...func(gatewayFiles)) googleGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	const models = `{
		"models":{
			"gemini-4-neon-high":{"model":"MODEL_PLACEHOLDER_M532","displayName":"Gemini 4 Neon (High)","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true},
			"gemini-4-neon-xhigh":{"model":"MODEL_PLACEHOLDER_M535","displayName":"Gemini 4 Neon (XHigh)","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true}
		},
		"groupedModels":{"gemini-4-neon":{"supportedThinkingLevels":[{"thinkingSuffix":"high"},{"thinkingSuffix":"xhigh"}]}}
	}`
	calls := &atomic.Int64{}
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "enerateContent"):
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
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
	for _, change := range configure {
		change(files)
	}
	files.addLogin(t, "antigravity", "test@example.com", fake.proxyURL, false)
	files.setInLogin(t, "antigravity-test@example.com.json", "project_id", "made-up-project")
	return googleGateway{noLoginGateway{files.startServing(t, neonHigh, neonXHigh), fake}, calls}
}

func googleRateLimit() string {
	return fmt.Sprintf(googleRefusal, "Resource has been exhausted (e.g. check quota).", "RATE_LIMIT_EXCEEDED", "", "")
}

func throttleGoogle(w http.ResponseWriter) {
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, googleRateLimit())
}

func refuseGoogleRequest(w http.ResponseWriter) {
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
	pauses := []int{1, 2, 4, 8, 16, 30, 30, 30}
	for i, seconds := range pauses {
		round := i + 1
		for _, call := range []pathCall{high, xhigh} {
			got := g.refusedAs(agyUserAgent, call)
			if got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") {
				t.Fatalf("round %d %s: %+v", round, call.path, got)
			}
		}
		opens := time.Now().Add(time.Duration(seconds) * time.Second)
		<-time.After(time.Second)
		if got := g.refusedAs(agyUserAgent, xhigh); got.status != http.StatusOK || !strings.Contains(got.whole, "hello") {
			t.Fatalf("xhigh in round %d: %+v", round, got)
		}
		if round == len(pauses) {
			ready.Store(true)
		}
		if seconds >= 8 {
			wait := checkGoogleCooldown(t, g.refusedAs(agyUserAgent, high), neonHigh, seconds)
			t.Logf("round %d high still paused for %s after xhigh succeeded", round, wait)
		}
		<-time.After(time.Until(opens))
	}
	if got := g.refusedAs(agyUserAgent, high); got.status != http.StatusOK || !strings.Contains(got.whole, "hello") {
		t.Fatalf("after recovery: %+v", got)
	}
	if refused := g.used("agent").Get("last_refused"); len(refused.Array()) != 0 {
		t.Errorf("rate limits listed as %s", refused.Raw)
	}
}

func TestGoogleThrottleCountsOneFailureForABurstAtExpiry(t *testing.T) {
	t.Parallel()
	const callers = 20
	pauses := []int{1, 2, 4}
	reached := make(chan struct{}, callers)
	release := make(chan struct{})
	g := startNeonGateway(t, noRoutes, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
		if model == neonXHigh {
			serveGoogle(w, r)
			return
		}
		if n > int64(len(pauses)) {
			reached <- struct{}{}
			<-release
		}
		throttleGoogle(w)
	})
	for _, seconds := range pauses {
		if got := g.refusedAs(agyUserAgent, onGeminiPaths(neonHigh)[0]); got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") {
			t.Fatalf("before the burst: %+v", got)
		}
		<-time.After(time.Duration(seconds) * time.Second)
	}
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
	deadline := time.After(20 * time.Second)
	for range callers {
		select {
		case <-reached:
			sent++
		case reply := <-replies:
			checkGoogleCooldown(t, reply, neonHigh, 8)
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
	checkGoogleCooldown(t, g.refusedAs(agyUserAgent, onGeminiPaths(neonHigh)[0]), neonHigh, 8)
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

func TestGoogleThrottleLastsThroughAllThreeRetries(t *testing.T) {
	t.Parallel()
	g := startGoogleGateway(t, liveRetry, func(time.Time) string { return googleRateLimit() })
	call := onGeminiPaths(neonHigh)[0]
	for i, want := range []int64{4, 3, 3} {
		before := g.calls.Load()
		start := time.Now()
		got := g.refusedAs(agyUserAgent, call)
		elapsed, attempts := time.Since(start), g.calls.Load()-before
		t.Logf("caller %d waited %s, %d attempts reached Google", i+1, elapsed, attempts)
		if got.status != http.StatusTooManyRequests || !strings.Contains(got.message, "Resource has been exhausted") || attempts != want {
			t.Fatalf("want %d attempts and Google's 429, got %d and %+v", want, attempts, got)
		}
		if i == 2 && (elapsed < 85*time.Second || elapsed > 105*time.Second) {
			t.Errorf("at the cap, want three waits of 30s, got %s", elapsed)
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
	if status, body := g.call(http.MethodPost, call.path, "client-long", call.body, nil); status != http.StatusOK {
		t.Errorf("%d %s", status, body)
	}
	if calls := g.calls.Load(); calls != 1 {
		t.Errorf("%d calls reached Google", calls)
	}
}

func neonConversationTurn(messages bool, turn int, signed bool) pathCall {
	var history strings.Builder
	for i := 1; i < turn; i++ {
		signature := ""
		if signed {
			value := strings.Repeat("A", 128)
			signature = `,"thoughtSignature":"` + value + `"`
			if messages {
				signature = `{"type":"thinking","thinking":"test","signature":"` + value + `"},`
			}
		}
		if messages {
			fmt.Fprintf(&history, `{"role":"user","content":"question %d"},{"role":"assistant","content":[%s{"type":"text","text":"hello"}]},`, i, signature)
		} else {
			fmt.Fprintf(&history, `{"role":"user","parts":[{"text":"question %d"}]},{"role":"model","parts":[{"text":"hello"%s}]},`, i, signature)
		}
	}
	if messages {
		return pathCall{"/v1/messages", fmt.Sprintf(`{"model":"gemini-4-neon","stream":true,"max_tokens":24000,"output_config":{"effort":"high"},"thinking":{"type":"adaptive"},"messages":[%s{"role":"user","content":"question %d"}]}`, history.String(), turn)}
	}
	return pathCall{onGeminiPaths(googleModel)[1].path, fmt.Sprintf(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"contents":[%s{"role":"user","parts":[{"text":"question %d"}]}]}`, history.String(), turn)}
}

func startNeonConversationGateway(t *testing.T, generate func(http.ResponseWriter, *http.Request, string, int64)) googleGateway {
	t.Helper()
	const route = "model-routing: {enabled: true, routes: [{model: gemini-4-neon, fallbacks: [{model: gpt-6.3-astra}, {model: claude-opus-5-5}, {model: claude-opus-5-5-high}]}]}\n"
	return startNeonGateway(t, route+liveRetry, generate, func(files gatewayFiles) {
		files.edit(t, "  strategy: fill-first", "  strategy: weighted-round-robin\n  session-affinity: true\n  session-affinity-subagents: true\n  session-affinity-rebind-on: any")
		files.edit(t, "oauth: {auth-dir: ", "oauth: {model-alias: {antigravity: [{name: gemini-4-neon-xhigh, alias: gemini-4-neon, fork: true}]}, auth-dir: ")
	})
}

func TestGoogleThrottleWhenTheEffortIsKnownAfterRouting(t *testing.T) {
	for _, path := range []string{"agy", "messages"} {
		for _, seconds := range []int{1, 14} {
			t.Run(fmt.Sprintf("%s/%ds", path, seconds), func(t *testing.T) {
				t.Parallel()
				g := startNeonConversationGateway(t, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
					if n >= 2 && model != neonHigh {
						t.Errorf("turn reached Google as %s, want %s", model, neonHigh)
					}
					if n == 3 {
						if seconds > 1 {
							w.Header().Set("Retry-After", strconv.Itoa(seconds))
							refuseGoogleRequest(w)
						} else {
							throttleGoogle(w)
						}
						return
					}
					serveGoogle(w, r)
				})
				ask := func(session string, turn int, signed bool) {
					t.Helper()
					call := neonConversationTurn(path == "messages", turn, signed)
					headers := map[string]string{"X-Session-ID": session}
					if path == "agy" {
						headers["User-Agent"] = agyUserAgent
					}
					g.mustCall(call.path, "client-agent", call.body, headers)
				}
				ask("conversation", 1, false)
				ask("conversation", 2, true)
				start := time.Now()
				ask("new", 1, false)
				fallbacks := 1
				if seconds > 1 {
					ask("unsigned", 3, false)
					fallbacks++
				}
				eventually(t, "the gateway logs all fallbacks to Astra", func() bool {
					return strings.Count(g.log.String(), "served_model=gpt-6.3-astra") >= fallbacks
				}, g.log.String)
				if g.calls.Load() != 3 || strings.Count(g.log.String(), "served_model=gpt-6.3-astra") != fallbacks {
					t.Fatalf("want %d immediate fallbacks to Astra, %d calls reached Google", fallbacks, g.calls.Load())
				}
				ask("conversation", 3, true)
				elapsed := time.Since(start)
				t.Logf("signed turn served after %s", elapsed)
				if elapsed < time.Duration(seconds)*time.Second || g.calls.Load() != 4 || strings.Count(g.log.String(), "served_model=gpt-6.3-astra") != fallbacks {
					t.Errorf("after %s, %d calls reached Google, want the signed turn to stay on Google and wait for high", elapsed, g.calls.Load())
				}
			})
		}
	}
}

func TestGoogleThrottleDoesNotWaitForALongOrUsedUpVariant(t *testing.T) {
	for name, refusal := range map[string]string{
		"outside the retry interval": fmt.Sprintf(googleRefusal, "Try later", "RATE_LIMIT_EXCEEDED", "", retryIn(time.Minute)),
		"used up":                    fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", "", retryIn(15*time.Second)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startNeonConversationGateway(t, func(w http.ResponseWriter, r *http.Request, model string, n int64) {
				if n == 1 {
					serveGoogle(w, r)
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, refusal)
			})
			first := neonConversationTurn(false, 1, false)
			g.mustCall(first.path, "client-agent", first.body, map[string]string{"X-Session-ID": "conversation"})
			g.mustCall(first.path, "client-agent", first.body, map[string]string{"X-Session-ID": "new"})
			next := neonConversationTurn(false, 2, true)
			start := time.Now()
			code, body := g.call(http.MethodPost, next.path, "client-agent", next.body, map[string]string{"X-Session-ID": "conversation", "User-Agent": agyUserAgent})
			if code != http.StatusTooManyRequests || g.calls.Load() != 2 || time.Since(start) >= 10*time.Second {
				t.Errorf("after %s, %d calls reached Google, want immediate refusal: %d %s", time.Since(start), g.calls.Load(), code, body)
			}
		})
	}
}
