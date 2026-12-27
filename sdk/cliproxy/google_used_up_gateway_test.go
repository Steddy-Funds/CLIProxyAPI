package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	googleModel       = "gemini-4-neon"
	googleModels      = `{"models":{"gemini-4-neon-high":{"displayName":"Gemini 4 Neon (High)","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true},"gemini-4-neon-low":{"displayName":"Gemini 4 Neon (Low)","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true},"gemini-3.8-flash":{"displayName":"Gemini 3.8 Flash","maxTokens":1048576,"maxOutputTokens":65535,"supportsThinking":true}}}`
	googleRefusal     = `{"error":{"code":429,"message":%q,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q,"domain":"cloudcode-pa.googleapis.com","metadata":{"model":"gemini-4-neon-high"%s}}%s]}}`
	googleIsTheRoute  = "model-routing: {enabled: true, routes: [{model: gemini-4-neon, except-keys: [agent], fallbacks: [{model: claude-opus-5-5}]}]}\n" + noRoutes
	fromVariantToLow  = "model-routing: {enabled: true, routes: [{model: gemini-4-neon-high, fallbacks: [{model: gemini-4-neon-low}]}]}\n" + noRoutes
	googleSaysNoQuota = "Individual quota reached. Please upgrade your subscription to increase your limits."
)

func googleIsUsedUpUntil(opens time.Time) string {
	left := time.Until(opens).Round(time.Second)
	return fmt.Sprintf(googleRefusal, fmt.Sprintf("%s Resets in %s.", googleSaysNoQuota, left), "QUOTA_EXHAUSTED",
		fmt.Sprintf(`,"quotaResetDelay":%q,"quotaResetTimeStamp":%q`, left, opens.UTC().Format(time.RFC3339)), retryIn(left))
}

func retryIn(wait time.Duration) string {
	return fmt.Sprintf(`,{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"%.0fs"}`, wait.Seconds())
}

func onGoogle(call pathCall) pathCall {
	names := strings.NewReplacer("gpt-6.2-sol", googleModel, "claude-opus-5-5", googleModel)
	return pathCall{names.Replace(call.path), names.Replace(call.body)}
}

type googleGateway struct {
	noLoginGateway
	calls *atomic.Int64
}

func startGoogleGateway(t *testing.T, routing string, says func(opens time.Time) string) googleGateway {
	t.Helper()
	return startGoogleGatewayPerModel(t, routing, func(_ string, opens time.Time) string { return says(opens) })
}

func startGoogleGatewayPerModel(t *testing.T, routing string, says func(model string, opens time.Time) string) googleGateway {
	t.Helper()
	return startGoogleGatewayAnswering(t, routing, func(model string, opens time.Time) (int, string) {
		return http.StatusTooManyRequests, says(model, opens)
	})
}

func startGoogleGatewayAnswering(t *testing.T, routing string, says func(model string, opens time.Time) (status int, body string)) googleGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.opensAt = time.Now().Add(150 * time.Minute).Truncate(time.Minute).Add(30 * time.Second)
	calls := &atomic.Int64{}
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "enerateContent"):
			calls.Add(1)
			body, _ := io.ReadAll(r.Body)
			status, answer := says(ojson.GetBytes(body, "model").String(), fake.opensAt)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		case strings.HasSuffix(r.URL.Path, ":fetchAvailableModels"):
			_, _ = io.WriteString(w, googleModels)
		case r.URL.Path == "/token":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
		default:
			_, _ = io.WriteString(w, "{}")
		}
	}
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.edit(t, noRoutes, routing)
	files.addLogin(t, "antigravity", "emma@example.com", fake.proxyURL, false)
	files.setInLogin(t, "antigravity-emma@example.com.json", "project_id", "made-up-project")
	return googleGateway{noLoginGateway{files.startServing(t, "house-model", googleModel), fake}, calls}
}

func TestCodexIsToldWhenGoogleOpensFromTheFirstCallOn(t *testing.T) {
	t.Parallel()
	for name, routing := range map[string]string{"no route": noRoutes, "a route that ends here for this key": googleIsTheRoute} {
		for i, first := range codexCalls[:5] {
			t.Run(fmt.Sprint(name, " ", i, first.path), func(t *testing.T) {
				t.Parallel()
				g := startGoogleGateway(t, routing, googleIsUsedUpUntil)
				g.checkCodexPaths("Antigravity", []pathCall{onGoogle(first)})
				if !g.emptyOn("antigravity", googleModel) {
					t.Errorf("listed %s", g.used("agent").Get("last_refused").Raw)
				}
				for _, next := range codexCalls[:5] {
					g.checkCodexPaths("Antigravity", []pathCall{onGoogle(next)})
				}
				if calls := g.calls.Load(); calls != 1 {
					t.Errorf("%d calls reached Google", calls)
				}
			})
		}
		for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
			t.Run(name+" websocket "+path, func(t *testing.T) {
				t.Parallel()
				g := startGoogleGateway(t, routing, googleIsUsedUpUntil)
				for range 2 {
					frame := turn(t, g.websocket(path, "client-agent"), onGoogle(pathCall{body: websocketTurn}).body)
					if frame.Get("type").String() != "error" || frame.Get("status").Int() != http.StatusTooManyRequests {
						t.Errorf("%s", frame.Raw)
					}
					g.checkUsedUpOnCodex("Antigravity", frame.Get("headers.Retry-After").String(), frame.Get("error"))
				}
				if calls := g.calls.Load(); calls != 1 {
					t.Errorf("%d calls reached Google", calls)
				}
			})
		}
	}
}

func TestGoogleIsUsedUpForTheEffortAskedOnly(t *testing.T) {
	t.Parallel()
	g := startGoogleGateway(t, noRoutes, googleIsUsedUpUntil)
	for calls, effort := range []string{"low", "low", "high", "high", "low"} {
		call := onGoogle(codexCalls[0])
		call.body = strings.Replace(call.body, "{", fmt.Sprintf(`{"reasoning":{"effort":%q},`, effort), 1)
		g.checkCodexPaths("Antigravity", []pathCall{call})
		if reached, want := g.calls.Load(), min(int64(calls)/2+1, 2); reached != want {
			t.Errorf("call %d at %s: %d calls reached Google, want %d", calls, effort, reached, want)
		}
	}
}

func TestAnotherGoogleModelIsNotUsedUpWithIt(t *testing.T) {
	t.Parallel()
	const full = "No capacity available"
	g := startGoogleGatewayPerModel(t, noRoutes, func(model string, opens time.Time) string {
		if model == "gemini-4-neon-high" {
			return googleIsUsedUpUntil(opens)
		}
		return fmt.Sprintf(googleRefusal, full, "MODEL_CAPACITY_EXHAUSTED", "", retryIn(40*time.Second))
	})
	atHigh := onGoogle(codexCalls[0])
	atLow := strings.Replace(atHigh.body, "{", `{"reasoning":{"effort":"low"},`, 1)
	anotherModel := strings.Replace(atHigh.body, googleModel, "gemini-3.8-flash", 1)
	g.checkCodexPaths("Antigravity", []pathCall{atHigh})
	for _, body := range []string{atLow, anotherModel} {
		for _, says := range []string{full, coolingDown} {
			if status, header, refusal := g.answer(atHigh.path, "client-agent", body); status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "" || !strings.HasPrefix(refusal.Get("error.message").String(), says) {
				t.Errorf("%d %v %s", status, header, refusal.Raw)
			}
		}
	}
	g.checkCodexPaths("Antigravity", []pathCall{atHigh})
}

func TestARouteGoesOnFromAUsedUpGoogleLoginFromTheFirstCallOn(t *testing.T) {
	t.Parallel()
	for i, first := range codexCalls[:5] {
		t.Run(fmt.Sprint(i, first.path), func(t *testing.T) {
			t.Parallel()
			g := startGoogleGateway(t, googleIsTheRoute, googleIsUsedUpUntil)
			for range 2 {
				call := onGoogle(first)
				if status, body := g.call(http.MethodPost, call.path, "client-long", call.body, nil); status != http.StatusOK {
					t.Errorf("%d %s", status, body)
				}
			}
			if calls := g.calls.Load(); calls != 1 {
				t.Errorf("%d calls reached Google", calls)
			}
		})
	}
}

func TestTheUnavailableAnswerNamesAUsedUpGoogleLogin(t *testing.T) {
	t.Parallel()
	g := startGoogleGateway(t, fromVariantToLow, googleIsUsedUpUntil)
	const call = `{"model":"gemini-4-neon-high","messages":[{"role":"user","content":"hi"}]}`
	if status, _, body := g.answer("/v1/chat/completions", "client-agent", call); status != http.StatusTooManyRequests || !strings.HasPrefix(body.Get("error.message").String(), googleSaysNoQuota) {
		t.Errorf("%d %s", status, body.Raw)
	}
	status, header, body := g.answer("/v1/chat/completions", "client-agent", call)
	if status != http.StatusServiceUnavailable || body.Get("error.code").String() != "internal_server_error" || header.Get("Retry-After") != "" ||
		!g.usedUp("Antigravity", "antigravity", "gemini-4-neon-high")(body.Get("error.message").String()) {
		t.Errorf("%d %v %s", status, header, body.Raw)
	}
}

func TestOtherPathsKeepTheirAnswerWhenGoogleIsUsedUp(t *testing.T) {
	t.Parallel()
	for _, call := range slices.Concat(messagesCalls, otherCalls[2:3], otherCalls[7:9]) {
		call = onGoogle(call)
		t.Run(call.path, func(t *testing.T) {
			t.Parallel()
			g := startGoogleGateway(t, noRoutes, googleIsUsedUpUntil)
			for _, says := range []string{googleSaysNoQuota, coolingDown} {
				status, header, body := g.answer(call.path, "client-agent", call.body)
				if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "" || !strings.HasPrefix(body.Get("error.message").String(), says) {
					t.Errorf("%d %v %s", status, header, body.Raw)
				}
			}
		})
	}
}

func TestWhatGoogleRefusesForLessThanItsQuotaIsAnsweredAsBefore(t *testing.T) {
	t.Parallel()
	const full, slowDown = "No capacity available for model gemini-4-neon-high on the server", "Resource has been exhausted (e.g. check quota)."
	const usedUpWithNoTime = "used up and no time is known"
	for name, refusal := range map[string]string{
		"the model is full":          fmt.Sprintf(googleRefusal, full, "MODEL_CAPACITY_EXHAUSTED", "", retryIn(40*time.Second)),
		"the model is full for long": fmt.Sprintf(googleRefusal, full, "MODEL_CAPACITY_EXHAUSTED", "", retryIn(2*time.Hour)),
		"a short rate limit":         fmt.Sprintf(googleRefusal, slowDown, "RATE_LIMIT_EXCEEDED", "", retryIn(40*time.Second)),
		"no reason":                  fmt.Sprintf(`{"error":{"code":429,"message":%q,"status":"RESOURCE_EXHAUSTED"}}`, slowDown),
		usedUpWithNoTime:             fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", "", ""),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startGoogleGateway(t, noRoutes, func(time.Time) string { return refusal })
			call := onGoogle(codexCalls[0])
			next := "model_cooldown"
			if name == "no reason" {
				next = "429"
			}
			for _, code := range []string{"429", next} {
				status, header, body := g.answer(call.path, "client-agent", call.body)
				if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "" || body.Get("error.code").String() != code || body.Get("error.resets_at").Exists() {
					t.Errorf("%d %v %s", status, header, body.Raw)
				}
			}
			if frame := turn(t, g.websocket(call.path, "client-agent"), onGoogle(pathCall{body: websocketTurn}).body); frame.Get("error.resets_at").Exists() {
				t.Errorf("%s", frame.Raw)
			}
			if listed := g.used("agent").Get("last_refused"); (listed.Get("0.reason").String() == "empty") != (name == usedUpWithNoTime) {
				t.Errorf("listed %s", listed.Raw)
			}
		})
	}
}

func TestCodexIsToldWhenClaudeOpensFromTheFirstCallOn(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, noRoutes, aLoginIsUsedUp, aLoginServes, false)
	for range 2 {
		status, header, body := g.answer("/v1/responses", "client-agent", codexOnClaude)
		refusal := body.Get("error")
		opens := time.Unix(refusal.Get("resets_at").Int(), 0)
		if status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "false" || refusal.Get("type").String() != usageLimitReached ||
			!strings.HasPrefix(refusal.Get("message").String(), "Gateway: every Claude login has used up its limit. Opens ") || opens.Sub(g.fake.opensAt).Abs() > time.Minute {
			t.Errorf("%d %v %s", status, header, body.Raw)
		}
	}
}

func TestCodexsOwnRefusalReachesCodexWordForWord(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, noRoutes, aLoginServes, aLoginIsUsedUp, false)
	status, _, body := g.answer("/v1/responses", "client-agent", codexCall)
	if refusal := body.Get("error"); status != http.StatusTooManyRequests || refusal.Get("message").String() != "The usage limit has been reached" ||
		refusal.Get("plan_type").String() != "pro" || refusal.Get("resets_at").Int() != g.fake.opensAt.Unix() {
		t.Errorf("%d %s", status, body.Raw)
	}
}

func TestAClaudeRefusalWithoutAUsedUpLimitReachesCodexAsItIs(t *testing.T) {
	t.Parallel()
	const slowDown = `{"type":"error","error":{"type":"rate_limit_error","message":"Number of requests has exceeded your per-minute rate limit."}}`
	g := startClaudeGateway(t, []string{"anna"}, func(w http.ResponseWriter, _ *fakeProviders, _ string) {
		w.Header().Set("Retry-After", "50")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, slowDown)
	})
	if status, header, body := g.answer("/v1/responses", "client-agent", codexOnClaude); status != http.StatusTooManyRequests || header.Get("X-Should-Retry") != "" ||
		body.Get("error.message").String() != "Number of requests has exceeded your per-minute rate limit." || body.Get("error.type").String() != "rate_limit_error" || body.Get("error.resets_at").Exists() {
		t.Errorf("%d %v %s", status, header, body.Raw)
	}
	if status, _, body := g.answer("/v1/responses", "client-agent", codexOnClaude); status != http.StatusTooManyRequests || !strings.HasPrefix(body.Get("error.message").String(), coolingDown) {
		t.Errorf("%d %s", status, body.Raw)
	}
}

func TestAnotherClaudeLoginServesWhenOneIsUsedUp(t *testing.T) {
	t.Parallel()
	refused := &atomic.Int64{}
	g := startClaudeGateway(t, []string{"anna", "carl"}, func(w http.ResponseWriter, fake *fakeProviders, login string) {
		if login == "anna" {
			refused.Add(1)
			fake.sayTheLimitIsUsedUp(w, true)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, claudeStream)
	})
	for range 4 {
		if status, body := g.call(http.MethodPost, "/v1/responses", "client-agent", codexOnClaude, nil); status != http.StatusOK {
			t.Errorf("%d %s", status, body)
		}
	}
	if refused.Load() != 1 {
		t.Errorf("the used-up login was asked %d times", refused.Load())
	}
}

var codexOnClaude = strings.Replace(codexCall, "gpt-6.2-sol", "claude-opus-5-5", 1)

func startClaudeGateway(t *testing.T, logins []string, says func(w http.ResponseWriter, fake *fakeProviders, login string)) noLoginGateway {
	t.Helper()
	upstream, _ := fakeUpstream(t)
	fake := fakeProvidersBehindAProxy(t)
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			fake.answer(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		says(w, fake, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer made-up-token-of-"))
	}
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.withLoginsForKeys(t, upstream)
	for _, login := range logins {
		files.addLogin(t, "claude", login+"@example.com", fake.proxyURL, false)
		files.setInLogin(t, "claude-"+login+"@example.com.json", "access_token", "made-up-token-of-"+login)
	}
	return noLoginGateway{files.startServing(t, "house-model", "claude-opus-5-5"), fake}
}
