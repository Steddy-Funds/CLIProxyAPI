package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	agyUserAgent               = "antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; auth_method=gateway)"
	agyOnGoogleLogin           = "antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; auth_method=consumer)"
	sayHi                      = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	everyAntigravityLoginIsOff = "Gateway: every Antigravity login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."
	googleSignedOut            = `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`
)

type refusedCall struct {
	status                     int
	retryAfter, message, whole string
}

func (g *gateway) refusedAs(userAgent string, call pathCall) refusedCall {
	g.t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+g.address+call.path, strings.NewReader(call.body))
	if err != nil {
		g.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer client-agent")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		g.t.Fatal(err)
	}
	return refusedCall{response.StatusCode, response.Header.Get("Retry-After"), ojson.GetBytes(body, "error.message").String(), string(body)}
}

func onGeminiPaths(model string) []pathCall {
	return []pathCall{
		{"/v1beta/models/" + model + ":generateContent", sayHi},
		{"/v1beta/models/" + model + ":streamGenerateContent?alt=sse", sayHi},
		{"/v1beta/models/" + model + ":streamGenerateContent", sayHi},
	}
}

func (g noLoginGateway) checkOnlyAgyIsTold(status int, says func(string) bool, calls []pathCall) {
	g.t.Helper()
	for _, call := range calls {
		told := g.refusedAs(agyUserAgent, call)
		if told.status != status || !says(told.message) {
			g.t.Errorf("%s: %+v", call.path, told)
		}
		g.checkRetryAfterIsTheTimeInTheText(call, told)
		for _, other := range []string{"", agyOnGoogleLogin, "google-genai-sdk/1.30.0"} {
			kept := g.refusedAs(other, call)
			if kept.status != http.StatusServiceUnavailable || !says(kept.message) || withoutTimes(kept).message != withoutTimes(told).message {
				g.t.Errorf("%s as %q: %+v", call.path, other, kept)
			}
		}
	}
}

func (g noLoginGateway) checkRetryAfterIsTheTimeInTheText(call pathCall, told refusedCall) {
	g.t.Helper()
	if told.status != http.StatusTooManyRequests {
		return
	}
	left := resetPart.FindStringSubmatch(told.message)
	if left == nil {
		g.t.Fatalf("%s: %+v", call.path, told)
	}
	wait, err := time.ParseDuration(left[1])
	if err != nil || told.retryAfter != fmt.Sprint(int(wait.Seconds())) {
		g.t.Errorf("%s: Retry-After %q for %s", call.path, told.retryAfter, left[1])
	}
}

func TestAntigravityStopsWhenNoLoginCanServe(t *testing.T) {
	t.Parallel()
	const needsASignIn = "auth_unavailable: Gateway: every Codex login needs a new sign-in: no auth available (providers=codex, model=gpt-6.2-sol)"
	for name, state := range map[string]struct {
		routing               string
		claudeSays, codexSays int32
		claudeIsOff           bool
		status                int
		says                  func(noLoginGateway) func(string) bool
	}{
		"a sign-in is needed":                 {codexOnlyRoute, aLoginServes, aLoginIsSignedOut, false, http.StatusBadRequest, exactly(needsASignIn)},
		"used up":                             {codexOnlyRoute, aLoginServes, aLoginIsUsedUp, false, http.StatusTooManyRequests, usedUpFor("Codex")},
		"some of each and one opens":          {claudeAndCodexRoutes, aLoginIsSignedOut, aLoginIsUsedUp, false, http.StatusTooManyRequests, usedUpFor("Codex")},
		"both used up":                        {claudeAndCodexRoutes, aLoginIsUsedUp, aLoginIsUsedUp, false, http.StatusTooManyRequests, usedUpFor("Claude and Codex")},
		"used up and no time is known":        {codexOnlyRoute, aLoginServes, aLoginIsUsedUpWithNoTime, false, http.StatusServiceUnavailable, startingWith("auth_unavailable: Gateway: every Codex login has used up its limit: ")},
		"a short cooldown for an error":       {codexOnlyRoute, aLoginServes, aLoginFails, false, http.StatusServiceUnavailable, startingWith(noLoginAndNoReason)},
		"one signed out and one that fails":   {claudeAndCodexRoutes, aLoginFails, aLoginIsSignedOut, false, http.StatusServiceUnavailable, startingWith(noLoginAndNoReason)},
		"one switched off and one signed out": {claudeAndCodexRoutes, aLoginServes, aLoginIsSignedOut, true, http.StatusBadRequest, exactly(needsASignIn)},
		"one switched off and one used up":    {claudeAndCodexRoutes, aLoginServes, aLoginIsUsedUp, true, http.StatusTooManyRequests, usedUpFor("Codex")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startNoLoginGateway(t, state.routing, state.claudeSays, state.codexSays, state.claudeIsOff)
			calls := onGeminiPaths("gpt-6.2-sol")
			g.untilNoLoginIsLeft(calls[0])
			g.checkOnlyAgyIsTold(state.status, state.says(g), calls)
		})
	}
}

func usedUpFor(names string) func(noLoginGateway) func(string) bool {
	return func(g noLoginGateway) func(string) bool { return g.usedUp(names, "codex", "gpt-6.2-sol") }
}

func TestAntigravityStopsWhenItsOwnLoginCannotServe(t *testing.T) {
	t.Parallel()
	calls := onGeminiPaths("gemini-4-neon-high")
	t.Run("used up", func(t *testing.T) {
		t.Parallel()
		g := startGoogleGateway(t, fromVariantToLow, googleIsUsedUpUntil)
		if googlesOwn := g.refusedAs(agyUserAgent, calls[0]); googlesOwn.status != http.StatusTooManyRequests || !strings.HasPrefix(googlesOwn.message, googleSaysNoQuota) {
			t.Errorf("%+v", googlesOwn)
		}
		g.checkOnlyAgyIsTold(http.StatusTooManyRequests, g.usedUp("Antigravity", "antigravity", "gemini-4-neon-high"), calls)
	})
	const sayHiInOneToken = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":1}}`
	for _, model := range []string{"gemini-4-neon-high", "gemini-4-neon"} {
		t.Run("a sign-in is needed, asked for "+model, func(t *testing.T) {
			t.Parallel()
			calls := append(onGeminiPaths(model), pathCall{"/v1beta/models/" + model + ":generateContent", sayHiInOneToken})
			g := startGoogleGatewayAnswering(t, noRoutes, func(string, time.Time) (int, string) { return http.StatusUnauthorized, googleSignedOut })
			g.untilNoLoginIsLeft(calls[0])
			g.checkOnlyAgyIsTold(http.StatusBadRequest, startingWith("auth_unavailable: Gateway: every Antigravity login needs a new sign-in: no auth available (providers=antigravity, model="+model+";")(g.noLoginGateway), calls)
		})
	}
}

func TestAntigravityGetsTheAnswersThatAlreadyStopItAsTheyAre(t *testing.T) {
	t.Parallel()
	for name, says := range map[string]func(time.Time) string{
		"used up": googleIsUsedUpUntil,
		"the model is full": func(time.Time) string {
			return fmt.Sprintf(googleRefusal, "No capacity available", "MODEL_CAPACITY_EXHAUSTED", "", retryIn(40*time.Second))
		},
		"no time is known": func(time.Time) string {
			return fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", "", "")
		},
	} {
		for i, call := range onGeminiPaths("gemini-4-neon-high") {
			t.Run(fmt.Sprint(name, " ", i), func(t *testing.T) {
				t.Parallel()
				asAgy, asAnother := startGoogleGateway(t, noRoutes, says), startGoogleGateway(t, noRoutes, says)
				for _, from := range []string{"Google", "the cooldown"} {
					told, kept := asAgy.refusedAs(agyUserAgent, call), asAnother.refusedAs("", call)
					if told.status != http.StatusTooManyRequests || withoutTimes(told) != withoutTimes(kept) || strings.HasPrefix(told.message, coolingDown) != (from == "the cooldown") {
						t.Errorf("from %s: %+v, want %+v", from, told, kept)
					}
				}
			})
		}
	}
}

func TestAntigravityIsRefusedByABudgetLikeOthers(t *testing.T) {
	t.Parallel()
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, strings.Replace(files.block(), "{name: agent, mode: free, ", "{name: agent, mode: spare, ", 1))
	g := files.startServing(t, "house-model")
	for _, call := range onGeminiPaths("claude-opus-5-5") {
		told, kept := g.refusedAs(agyUserAgent, call), g.refusedAs("", call)
		if told.status != http.StatusTooManyRequests || !strings.Contains(told.whole, `"code":"gateway_key_budget"`) || withoutTimes(told) != withoutTimes(kept) {
			t.Errorf("%s: %+v, want %+v", call.path, told, kept)
		}
	}
}

func TestAntigravityStopsWhenEveryLoginIsSwitchedOff(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]struct {
		routing, model, providers, says string
	}{
		"no route":                            {noRoutes, "claude-opus-5-5", "claude", everyClaudeLoginIsOff},
		"every model on the route":            {claudeAndCodexRoutes, "gpt-6.2-sol", "claude,codex", bothAreOff},
		"the model agy asks for, on no route": {noRoutes, "gemini-4-neon", "antigravity", everyAntigravityLoginIsOff},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream, attempts := fakeUpstream(t)
			files := gatewayIn(t, upstream, "")
			files.withLoginsForKeys(t, upstream)
			files.edit(t, noRoutes, state.routing)
			for _, provider := range []string{"claude", "codex", "antigravity"} {
				files.login(t, provider, "one", true)
				files.login(t, provider, "two", true)
			}
			g := files.startServing(t, "house-model")
			before := attempts.Load()
			calls := append(onGeminiPaths(state.model),
				pathCall{"/v1beta/interactions", fmt.Sprintf(`{"model":%q,"input":"hi"}`, state.model)},
				pathCall{"/v1beta/interactions", fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, state.model)})
			if countingFollowsNoRoute := state.routing == noRoutes; countingFollowsNoRoute {
				calls = append(calls, pathCall{"/v1beta/models/" + state.model + ":countTokens", sayHi})
			}
			for _, call := range calls {
				told := g.refusedAs(agyUserAgent, call)
				if told.status != http.StatusBadRequest || told.retryAfter != "" {
					t.Errorf("%s: %+v", call.path, told)
				}
				checkLoginsOff(t, ojson.Get(told.whole, "error"), "api_error", state.providers, state.says)
				for _, other := range []string{"", agyOnGoogleLogin, "google-genai-sdk/1.30.0"} {
					if kept := g.refusedAs(other, call); kept.status != http.StatusServiceUnavailable || kept.whole != told.whole || kept.retryAfter != "" {
						t.Errorf("%s as %q: %+v", call.path, other, kept)
					}
				}
			}
			for _, call := range onAnotherModel(slices.Concat(onOtherPaths(), codexCalls), state.model) {
				if asAgy, asAnother := g.refusedAs(agyUserAgent, call), g.refusedAs("", call); asAgy != asAnother || strings.Contains(call.path, "/chat/") && asAgy.status != http.StatusServiceUnavailable {
					t.Errorf("%s: %+v, want %+v", call.path, asAgy, asAnother)
				}
			}
			if attempts.Load() != before {
				t.Error("a call went upstream")
			}
		})
	}
}

func TestARouteGoesOnForAntigravityWhenItsFirstModelIsSwitchedOff(t *testing.T) {
	t.Parallel()
	upstream, attempts := fakeUpstream(t)
	g := routedGateway(t, upstream, false, "claude").startServing(t, "house-model", "gpt-6.2-sol")
	for _, call := range onGeminiPaths("claude-opus-5-5") {
		before := attempts.Load()
		if served := g.refusedAs(agyUserAgent, call); served.status != http.StatusOK || attempts.Load() == before {
			t.Errorf("%s: %+v", call.path, served)
		}
	}
}

func withoutTimes(r refusedCall) refusedCall {
	digits := regexp.MustCompile(`\d+`)
	for _, text := range []*string{&r.retryAfter, &r.message, &r.whole} {
		*text = digits.ReplaceAllString(*text, "N")
	}
	return r
}

func TestAntigravityIsToldOnItsOwnPathsOnly(t *testing.T) {
	t.Parallel()
	g := startNoLoginGateway(t, claudeAndCodexRoutes, aLoginIsUsedUp, aLoginIsUsedUp, false)
	g.untilNoLoginIsLeft(pathCall{"/v1/messages", claudeCall}, pathCall{"/v1/responses", codexCall})
	for _, call := range slices.Concat(onOtherPaths(), codexCalls) {
		asAgy, asAnother := g.refusedAs(agyUserAgent, call), g.refusedAs("", call)
		if withoutTimes(asAgy) != withoutTimes(asAnother) {
			t.Errorf("%s: %+v, want %+v", call.path, asAgy, asAnother)
		}
	}
}
