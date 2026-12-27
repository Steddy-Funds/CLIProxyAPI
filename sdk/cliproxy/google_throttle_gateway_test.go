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
