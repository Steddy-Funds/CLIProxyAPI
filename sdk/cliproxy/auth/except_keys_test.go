package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestARouteHasNoFallbacksForItsExceptKeys(t *testing.T) {
	request := cliproxyexecutor.Request{Model: budgetModel + "(high)"}
	calls := map[string]func(*modelRouteTest, context.Context) error{
		"execute": func(r *modelRouteTest, ctx context.Context) error {
			_, err := r.manager.Execute(ctx, []string{"claude"}, request, cliproxyexecutor.Options{})
			return err
		},
		"stream": func(r *modelRouteTest, ctx context.Context) error {
			result, err := r.manager.ExecuteStream(ctx, []string{"claude"}, request, cliproxyexecutor.Options{})
			if err != nil {
				return err
			}
			for chunk := range result.Chunks {
				err = errors.Join(err, chunk.Err)
			}
			return err
		},
	}
	saysWhyOfClaude := func(err error) bool {
		var none *NoLogin
		return errors.As(err, &none) && slices.Equal(none.providers, []string{"claude"})
	}
	for name, first := range map[string]struct {
		login   func(*modelRouteTest)
		calls   []string
		refused func(error) bool
	}{
		"serves": {func(r *modelRouteTest) { r.loginAs("one", "claude", nil) }, []string{"one@" + request.Model}, nil},
		"serves and its models aren't listed yet": {func(r *modelRouteTest) {
			r.loginAs("one", "claude", nil)
			registry.GetGlobalRegistry().UnregisterClient("one")
		}, nil, func(err error) bool { return modelRouteFallbackReason(err) == routeNoCredentials }},
		"is refused by its provider": {func(r *modelRouteTest) {
			r.loginAs("one", "claude", nil)
			r.fail["one"] = modelRouteQuotaError()
		}, []string{"one@" + request.Model}, func(err error) bool { return statusCodeFromError(err) == 429 }},
		"needs a sign-in": {func(r *modelRouteTest) {
			r.loginAs("one", "claude", func(auth *Auth) {
				auth.Metadata = map[string]any{"email": "one@example.com"}
				refuseSignIn(auth)
			})
		}, nil, saysWhyOfClaude},
		"is switched off": {func(r *modelRouteTest) { r.switchedOff("one", "claude", nil) }, nil, func(err error) bool {
			off, ok := errors.AsType[*LoginsOff](err)
			return ok && slices.Equal(off.Providers, []string{"claude"})
		}},
		"is withheld by the budget": {func(r *modelRouteTest) {
			r.loginAs("one", "claude", nil)
			r.manager.SetKeyBudget(&managerBudget{withheld: []string{"one"}})
		}, nil, func(err error) bool {
			denied, ok := errors.AsType[*BudgetDenied](err)
			return ok && denied.Provider == "claude"
		}},
	} {
		for how, call := range calls {
			for key, isExcepted := range map[string]bool{"agents": true, "Agents": false, "app": false, "": false} {
				t.Run(name+"/"+how+"/"+key, func(t *testing.T) {
					r := newModelRouteTest(t, budgetModel, codexModel)
					r.cfg.ModelRouting.Routes[0].ExceptKeys = []string{"long", "agents"}
					r.manager.SetConfig(r.cfg)
					first.login(r)
					r.loginAs("two", "codex", nil)
					ctx := context.Background()
					if key != "" {
						ctx = WithBudgetKey(ctx, key)
					}
					err := call(r, ctx)
					switch {
					case first.refused == nil && err != nil, first.refused != nil && !isExcepted && err != nil:
						t.Error(err)
					case first.refused != nil && isExcepted && !first.refused(err):
						t.Errorf("%T %v", err, err)
					}
					want := slices.Clone(first.calls)
					if first.refused != nil && !isExcepted {
						want = append(want, "two@"+codexModel+"(high)")
					}
					r.wantCalls(want...)
				})
			}
		}
	}
}

func TestExceptKeysStayOnTheProvidersOfTheRoute(t *testing.T) {
	r := newModelRouteTest(t, budgetModel, codexModel)
	r.cfg.ModelRouting.Routes[0].Providers = []string{"claude"}
	r.cfg.ModelRouting.Routes[0].ExceptKeys = []string{"agents"}
	r.manager.SetConfig(r.cfg)
	r.login("elsewhere", "antigravity", budgetModel)
	r.loginAs("two", "codex", nil)
	request := cliproxyexecutor.Request{Model: budgetModel}
	_, err := r.manager.Execute(WithBudgetKey(context.Background(), "agents"), []string{"antigravity"}, request, cliproxyexecutor.Options{})
	if modelRouteFallbackReason(err) != routeNoCredentials {
		t.Errorf("%T %v", err, err)
	}
	r.wantCalls()
}

func TestATurnOfAnExceptKeyLeavesTheFallbackItsConnectionRunsOn(t *testing.T) {
	toCodex := []internalconfig.ModelRouteTarget{{Model: codexModel}}
	toAnotherProvider := []internalconfig.ModelRouteTarget{{Model: budgetModel, Providers: []string{"antigravity"}}}
	for name, first := range map[string]struct {
		fallbacks []internalconfig.ModelRouteTarget
		fails     error
		pinned    string
		exempt    bool
		served    string
		refused   error
	}{
		"another model":                        {toCodex, modelRouteQuotaError(), "", false, "two", errBoundToAFallback},
		"another provider":                     {toAnotherProvider, modelRouteQuotaError(), "", false, "elsewhere", errBoundToAFallback},
		"another provider, kept on it":         {toAnotherProvider, nil, "elsewhere", false, "elsewhere", errBoundToAFallback},
		"another provider, chosen by a plugin": {toAnotherProvider, nil, "elsewhere", true, "elsewhere", nil},
		"the route's own one":                  {toCodex, nil, "", false, "one", nil},
		"the route's own, kept on it":          {toCodex, nil, "one", false, "one", nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := newModelRouteTest(t, budgetModel)
			r.cfg.ModelRouting.Routes[0].Providers = []string{"claude"}
			r.cfg.ModelRouting.Routes[0].Fallbacks = first.fallbacks
			r.cfg.ModelRouting.Routes[0].ExceptKeys = []string{"agents"}
			r.manager.SetConfig(r.cfg)
			r.loginAs("one", "claude", nil)
			r.loginAs("two", "codex", nil)
			r.login("elsewhere", "antigravity", budgetModel)
			r.fail["one"] = first.fails
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, turn := WithBudgetTurn(WithBudgetKey(ctx, "app"))
			call := ctx
			if first.exempt {
				call = WithModelRoutingExempt(ctx)
			}
			result, err := r.manager.ExecuteStream(call, []string{"claude", "antigravity"}, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: first.pinned}})
			if err != nil {
				t.Fatal(err)
			}
			for range result.Chunks {
			}
			if served, _, _ := strings.Cut(r.calls[len(r.calls)-1], "@"); served != first.served {
				t.Fatalf("%v", r.calls)
			}
			turn.RunsOn(first.served)
			if err := r.manager.AdmitNextTurn(ctx, turn); err != nil {
				t.Error(err)
			}
			if err := r.manager.AdmitNextTurn(WithBudgetKey(ctx, "agents"), turn); !errors.Is(err, first.refused) {
				t.Error(err)
			}
		})
	}
}
