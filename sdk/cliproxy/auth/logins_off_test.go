package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const codexModel = "gpt-6.2-sol"

func servedModel(provider string) string {
	return map[string]string{"claude": budgetModel, "codex": codexModel, "antigravity": "gemini-3.1-flash-lite"}[provider]
}

func (r *modelRouteTest) switchedOff(id, provider string, change func(*Auth)) {
	r.t.Helper()
	r.loginAs(id, provider, func(auth *Auth) {
		auth.Disabled, auth.Status, auth.StatusMessage = true, StatusDisabled, "disabled via management API"
		auth.Metadata = map[string]any{"disabled": true}
		if change != nil {
			change(auth)
		}
	})
}

func (r *modelRouteTest) loginAs(id, provider string, change func(*Auth)) {
	r.t.Helper()
	auth := &Auth{ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	if change != nil {
		change(auth)
	}
	r.add(auth, servedModel(provider))
	if isAuthDisabled(auth) {
		registry.GetGlobalRegistry().UnregisterClient(id)
	}
}

func TestLoginsOffIsSaidOnlyWhenEveryLoginIsSwitchedOffByHand(t *testing.T) {
	off := func(provider string, change func(*Auth)) func(*modelRouteTest) {
		return func(r *modelRouteTest) {
			r.switchedOff(provider+"-"+t.Name()+string(rune('a'+len(r.logins()))), provider, change)
		}
	}
	on := func(provider string, change func(*Auth)) func(*modelRouteTest) {
		return func(r *modelRouteTest) { r.loginAs(provider+"-on", provider, change) }
	}
	withoutModels := func(provider string) func(*modelRouteTest) {
		return func(r *modelRouteTest) {
			r.loginAs(provider+"-pending", provider, nil)
			registry.GetGlobalRegistry().UnregisterClient(provider + "-pending")
		}
	}
	allows := func(providers ...string) func(*modelRouteTest) {
		return func(r *modelRouteTest) {
			r.cfg.ModelRouting.Routes[0].Providers = providers
			r.manager.SetConfig(r.cfg)
		}
	}
	type setup = []func(*modelRouteTest)
	for name, test := range map[string]struct {
		model     string
		fallbacks []string
		setup     setup
		want      []string
	}{
		"both logins off":                      {budgetModel, nil, setup{off("claude", nil), off("claude", nil)}, []string{"claude"}},
		"with a thinking suffix":               {budgetModel + "(high)", nil, setup{off("claude", nil)}, []string{"claude"}},
		"another provider's login is on":       {budgetModel, nil, setup{off("claude", nil), on("codex", nil)}, []string{"claude"}},
		"no login at all":                      {budgetModel, nil, nil, nil},
		"one is on":                            {budgetModel, nil, setup{off("claude", nil), on("claude", nil)}, nil},
		"one is on and its list is pending":    {budgetModel, nil, setup{off("claude", nil), withoutModels("claude")}, nil},
		"one is on and doesn't have the model": {"claude-opus-5", nil, setup{off("claude", nil), on("claude", nil)}, nil},
		"one is signed out as well":            {budgetModel, nil, setup{off("claude", nil), off("claude", func(auth *Auth) { auth.RequiresSignIn = true })}, []string{"claude"}},
		"one lost its grant as well": {budgetModel, nil, setup{off("claude", nil), off("claude", func(auth *Auth) {
			auth.LastError = &Error{Code: "invalid_grant", Message: "invalid_grant"}
		})}, []string{"claude"}},
		"one is on hold at Anthropic": {budgetModel, nil, setup{off("claude", nil), off("claude", persistClaudeAccountOnHoldMetadata)}, nil},
		"one broke the terms": {"gemini-3.1-flash-lite", nil, setup{off("antigravity", nil), off("antigravity", func(auth *Auth) {
			auth.Metadata[antigravityTOSViolationMetaKey] = true
		})}, nil},
		"one was removed":                                {budgetModel, nil, setup{off("claude", nil), off("claude", func(auth *Auth) { auth.StatusMessage = removedByTheDashboard })}, []string{"claude"}},
		"all were removed":                               {budgetModel, nil, setup{off("claude", func(auth *Auth) { auth.StatusMessage = removedByTheDashboard })}, nil},
		"a typo":                                         {"claude-opus-55", nil, setup{off("claude", nil), off("codex", nil), off("antigravity", nil)}, nil},
		"another provider's model":                       {codexModel, nil, setup{off("claude", nil)}, nil},
		"a model the switched-off plan lacks":            {codexModel, nil, setup{off("codex", func(auth *Auth) { auth.Attributes["plan_type"] = "free" })}, nil},
		"a model the switched-off login hides":           {budgetModel, nil, setup{off("claude", func(auth *Auth) { auth.Attributes["excluded_models"] = "claude-opus-*" })}, nil},
		"an alias of a switched-off login":               {"best-gemini", nil, setup{off("antigravity", nil)}, []string{"antigravity"}},
		"a bare Gemini family":                           {"gemini-4-neon", nil, setup{off("antigravity", nil)}, []string{"antigravity"}},
		"Antigravity's list is pending":                  {"gemini-4-neon", nil, setup{off("antigravity", nil), withoutModels("antigravity")}, nil},
		"a model two providers have, both off":           {"claude-sonnet-4-6", nil, setup{off("claude", nil), off("antigravity", nil)}, []string{"claude", "antigravity"}},
		"a route over two providers, both off":           {budgetModel, []string{codexModel}, setup{off("codex", nil), off("claude", nil)}, []string{"claude"}},
		"a route over three providers, all off":          {budgetModel, []string{codexModel, "gemini-4-neon"}, setup{off("codex", nil), off("claude", nil), off("antigravity", nil)}, []string{"claude"}},
		"a route's second provider is on":                {budgetModel, []string{codexModel}, setup{off("claude", nil), on("codex", nil)}, []string{"claude"}},
		"a route's first provider is signed out as well": {budgetModel, []string{codexModel}, setup{off("claude", func(auth *Auth) { auth.RequiresSignIn = true }), on("codex", nil)}, []string{"claude"}},
		"a route's fallback nobody serves":               {budgetModel, []string{"made-up"}, setup{off("claude", nil)}, []string{"claude"}},
		"a route that allows one provider":               {"claude-sonnet-4-6", []string{"made-up"}, setup{off("claude", nil), off("antigravity", nil), allows("antigravity")}, []string{"antigravity"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newModelRouteTest(t, test.model, test.fallbacks...)
			r.manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"antigravity": {{Name: "gemini-4-neon-xhigh", Alias: "best-gemini"}}})
			for _, prepare := range test.setup {
				prepare(r)
			}
			var got []string
			refusal, goesOnFrom := r.manager.LoginsOffForUnroutable(test.model)
			if refusal != nil {
				got = refusal.Providers
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("switched off: %v, want %v", got, test.want)
			}
			var wantFrom []string
			if len(test.fallbacks) > 0 {
				wantFrom = test.want
			}
			if !slices.Equal(goesOnFrom, wantFrom) {
				t.Errorf("the route goes on from %v, want %v", goesOnFrom, wantFrom)
			}
		})
	}
}

func TestARouteGoesOnFromLoginsTheGatewayGaveUpOn(t *testing.T) {
	const gemini = "gemini-3.1-flash-lite"
	onHold := persistClaudeAccountOnHoldMetadata
	for name, test := range map[string]struct {
		model string
		setup func(*modelRouteTest)
		want  []string
	}{
		"on hold":           {budgetModel, func(r *modelRouteTest) { r.switchedOff("one", "claude", onHold) }, []string{"claude"}},
		"against the terms": {gemini, func(r *modelRouteTest) { r.switchedOff("one", "antigravity", againstGooglesTerms) }, []string{"antigravity"}},
		"one on hold and one off": {budgetModel, func(r *modelRouteTest) {
			r.switchedOff("one", "claude", onHold)
			r.switchedOff("two", "claude", nil)
		}, []string{"claude"}},
		"one on hold and one that serves": {budgetModel, func(r *modelRouteTest) {
			r.switchedOff("one", "claude", onHold)
			r.loginAs("two", "claude", nil)
		}, []string{"claude"}},
		"one off and one that doesn't have the model": {"claude-opus-5", func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.loginAs("two", "claude", nil)
		}, []string{"claude"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, fallbacks := range [][]string{{codexModel}, nil} {
				r := newModelRouteTest(t, test.model, fallbacks...)
				test.setup(r)
				want := test.want
				if fallbacks == nil {
					want = nil
				}
				if off, goesOnFrom := r.manager.LoginsOffForUnroutable(test.model); off != nil || !slices.Equal(goesOnFrom, want) {
					t.Errorf("fallbacks %v: %v, goes on from %v, want %v", fallbacks, off, goesOnFrom, want)
				}
			}
		})
	}
}

func TestARouteGoesPastModelsWhoseLoginsAreSwitchedOff(t *testing.T) {
	const gemini = "gemini-3.1-flash-lite"
	for name, test := range map[string]struct {
		setup     func(*modelRouteTest)
		allowed   []string
		providers []string
		servedBy  string
		off       []string
		says      string
	}{
		"the second is on": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.loginAs("two", "codex", nil)
			r.loginAs("three", "antigravity", nil)
		}, servedBy: "two"},
		"the third is on": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.switchedOff("two", "codex", nil)
			r.loginAs("three", "antigravity", nil)
		}, servedBy: "three"},
		"all are off": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.switchedOff("two", "codex", nil)
			r.switchedOff("three", "antigravity", nil)
		}, off: []string{"claude", "codex", "antigravity"}},
		"the others are signed out as well": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.switchedOff("two", "codex", signedOut)
			r.switchedOff("three", "antigravity", signedOut)
		}, off: []string{"claude", "codex", "antigravity"}},
		"the first is on hold": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", persistClaudeAccountOnHoldMetadata)
			r.loginAs("two", "codex", nil)
		}, servedBy: "two"},
		"the first is on hold and the second against the terms": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", persistClaudeAccountOnHoldMetadata)
			r.switchedOff("three", "antigravity", againstGooglesTerms)
		}, says: "auth_unavailable: no auth available"},
		"the first is on hold and the second is off": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", persistClaudeAccountOnHoldMetadata)
			r.switchedOff("two", "codex", nil)
		}, says: "auth_unavailable: no auth available"},
		"the first is on hold and the second signed out": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", persistClaudeAccountOnHoldMetadata)
			r.loginAs("two", "codex", func(auth *Auth) {
				auth.Metadata = map[string]any{"access_token": "made-up-token"}
				signedOut(auth)
			})
		}, says: "auth_unavailable: Gateway: every Codex login needs a new sign-in: no auth available"},
		"a provider the route doesn't allow has the model": {setup: func(r *modelRouteTest) {
			r.switchedOff("one", "claude", nil)
			r.add(&Auth{ID: "house", Provider: "house", Status: StatusActive}, budgetModel)
		}, allowed: []string{"claude"}, providers: []string{"house"}, off: []string{"claude"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newModelRouteTest(t, budgetModel, codexModel, gemini)
			r.cfg.ModelRouting.Routes[0].Providers = test.allowed
			r.manager.SetConfig(r.cfg)
			test.setup(r)
			providers := test.providers
			if providers == nil {
				providers = []string{"claude"}
			}
			response, err := r.manager.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
			if test.servedBy != "" {
				if err != nil || !strings.Contains(strings.Join(r.calls, " "), test.servedBy) || len(r.calls) != 1 {
					t.Fatalf("%v %v %s", r.calls, err, response.Payload)
				}
				return
			}
			r.wantCalls()
			if test.says != "" {
				if err == nil || err.Error() != test.says {
					t.Errorf("%v, want %s", err, test.says)
				}
				return
			}
			if refusal, ok := errors.AsType[*LoginsOff](err); !ok || !slices.Equal(refusal.Providers, test.off) {
				t.Errorf("%v, want %v switched off", err, test.off)
			}
		})
	}
}

func TestARouteGoesOnWhileItsFirstLoginIsJustBackOn(t *testing.T) {
	for name, state := range map[string]struct {
		listsItsModels bool
		servedBy       string
	}{
		"its models aren't listed yet":                     {false, "two"},
		"its models were listed since the call found none": {true, "one"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newModelRouteTest(t, budgetModel, codexModel)
			r.loginAs("one", "claude", nil)
			r.loginAs("two", "codex", nil)
			if !state.listsItsModels {
				registry.GetGlobalRegistry().UnregisterClient("one")
			}
			off, goesOnFrom := r.manager.LoginsOffForUnroutable(budgetModel)
			if off != nil || !slices.Equal(goesOnFrom, []string{"claude"}) {
				t.Fatalf("%v %v", off, goesOnFrom)
			}
			_, err := r.manager.Execute(context.Background(), goesOnFrom, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
			if err != nil || r.lastLogin() != state.servedBy {
				t.Errorf("%v %v", r.calls, err)
			}
		})
	}
}

func TestTheBudgetIsNotAskedAboutSwitchedOffLogins(t *testing.T) {
	request := cliproxyexecutor.Request{Model: budgetModel}
	calls := map[string]func(*modelRouteTest, cliproxyexecutor.Options) error{
		"execute": func(r *modelRouteTest, opts cliproxyexecutor.Options) error {
			_, err := executeOnClaude(r, request, opts)
			return err
		},
		"stream": func(r *modelRouteTest, opts cliproxyexecutor.Options) error {
			_, err := streamOnClaude(r, request, opts)
			return err
		},
	}
	pinned := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "one"}}
	for name, test := range map[string]struct {
		claudeOff, codexOff bool
		opts                cliproxyexecutor.Options
		off                 []string
		asked               [][]string
	}{
		"both are off":                           {claudeOff: true, codexOff: true, off: []string{"claude", "codex"}},
		"both are off, and the route is skipped": {claudeOff: true, codexOff: true, opts: pinned, off: []string{"claude"}},
		"the first is off":                       {claudeOff: true, asked: [][]string{{"codex"}}},
		"the second is off":                      {codexOff: true, asked: [][]string{{"claude"}}},
		"both are on":                            {asked: [][]string{{"claude", "codex"}}},
	} {
		for how, call := range calls {
			t.Run(name+", "+how, func(t *testing.T) {
				r := newModelRouteTest(t, budgetModel, codexModel)
				add := map[bool]func(string, string, func(*Auth)){true: r.switchedOff, false: r.loginAs}
				add[test.claudeOff]("one", "claude", nil)
				add[test.codexOff]("two", "codex", nil)
				budget := &managerBudget{whole: true}
				r.manager.SetKeyBudget(budget)
				err := call(r, test.opts)
				r.wantCalls()
				if !slices.EqualFunc(budget.asked, test.asked, slices.Equal[[]string]) {
					t.Errorf("asked about %v, want %v", budget.asked, test.asked)
				}
				var off []string
				if refusal, ok := errors.AsType[*LoginsOff](err); ok {
					off = refusal.Providers
				}
				if _, denied := errors.AsType[*BudgetDenied](err); denied == (test.off != nil) || !slices.Equal(off, test.off) {
					t.Errorf("%v, want %v switched off", err, test.off)
				}
			})
		}
	}
}

func TestLoginsOffNamesTheProvidersAndNoLogin(t *testing.T) {
	for want, providers := range map[string][]string{
		"every Claude login":                        {"claude"},
		"every Claude and Codex login":              {"claude", "codex"},
		"every Claude, Codex and Antigravity login": {"claude", "codex", "antigravity"},
	} {
		refusal := &LoginsOff{Providers: providers}
		if got := "Gateway: " + want + " is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help."; refusal.Error() != got {
			t.Errorf("%q, want %q", refusal.Error(), got)
		}
	}
}

func TestADirectSelectionSaysThatEveryLoginIsOff(t *testing.T) {
	apiKey := func(auth *Auth) { auth.Attributes[AttributeAuthKind] = AuthKindAPIKey }
	for name, test := range map[string]struct {
		setup func(*modelRouteTest)
		model string
		off   bool
	}{
		"both off":              {func(r *modelRouteTest) { r.switchedOff("two", "codex", nil) }, "", true},
		"both off, for a model": {func(r *modelRouteTest) { r.switchedOff("two", "codex", nil) }, codexModel, true},
		"both off, for a typo":  {func(r *modelRouteTest) { r.switchedOff("two", "codex", nil) }, "gpt-62-sol", false},
		"the other is a key":    {func(r *modelRouteTest) { r.loginAs("two", "codex", apiKey) }, "", true},
		"both off, and one signed out": {func(r *modelRouteTest) {
			r.switchedOff("two", "codex", func(auth *Auth) { auth.RequiresSignIn = true })
		}, "", true},
		"the other is cooling down":      {func(r *modelRouteTest) { r.loginAs("two", "codex", coolingDown) }, "", false},
		"the other failed its last call": {func(r *modelRouteTest) { r.loginAs("two", "codex", unauthorized) }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newModelRouteTest(t, "unrouted")
			r.switchedOff("one", "codex", nil)
			test.setup(r)
			if test.off {
				r.manager.SetKeyBudget(&managerBudget{whole: true})
			}
			_, err := r.manager.SelectAuthByKind(context.Background(), "codex", test.model, AuthKindOAuth, cliproxyexecutor.Options{})
			if err == nil {
				t.Fatal("a login was selected")
			}
			if _, off := err.(*LoginsOff); off != test.off {
				t.Errorf("%v", err)
			}
		})
	}
}

func coolingDown(auth *Auth) {
	auth.Unavailable, auth.Status, auth.NextRetryAfter = true, StatusError, time.Now().Add(time.Hour)
}

func unauthorized(auth *Auth) {
	auth.Unavailable, auth.Status, auth.LastError = true, StatusError, &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
}

func TestAPinnedLoginThatIsOffKeepsTheErrorWhileAnotherIsOn(t *testing.T) {
	r := newModelRouteTest(t, "unrouted")
	r.switchedOff("mine", "claude", nil)
	r.loginAs("other", "claude", nil)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "mine"}}
	_, err := r.manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: budgetModel}, opts)
	if err == nil || strings.Contains(err.Error(), "switched off") {
		t.Errorf("executed: %v", err)
	}
	if _, err = r.manager.SelectAuth(context.Background(), "claude", budgetModel, opts); err == nil || strings.Contains(err.Error(), "switched off") {
		t.Errorf("selected: %v", err)
	}
	r.wantCalls()
}
