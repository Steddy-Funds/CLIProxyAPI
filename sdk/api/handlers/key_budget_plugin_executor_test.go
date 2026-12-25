package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type oneKeyIsRefused struct {
	refused string
	asked   []string
	models  []string
	open    int
}

func (b *oneKeyIsRefused) Admit(key, askedModel string, providers []string, now time.Time) (coreauth.View, *coreauth.BudgetDenied) {
	b.asked = append(b.asked, providers...)
	b.models = append(b.models, askedModel)
	if key == b.refused {
		return coreauth.View{}, &coreauth.BudgetDenied{Key: key, Reason: coreauth.BudgetReasonPace, RetryAt: now.Add(time.Hour)}
	}
	b.open++
	return coreauth.NewView(nil, func() { b.open-- }), nil
}

func (b *oneKeyIsRefused) Release(view coreauth.View) { view.End() }

func (b *oneKeyIsRefused) HoldsInForce(string, time.Time) bool { return false }

func TestAPluginExecutorIsAskedForOnlyWithinTheBudget(t *testing.T) {
	const plugin = "websearch-plugin"
	budget := &oneKeyIsRefused{refused: "swarm"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetKeyBudget(budget)
	host := &handlerDirectExecutorRouteHost{}
	host.hasRouters = true
	host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: plugin}, true
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	handler.SetModelRouterHost(host)
	request := []byte(`{"model":"made-up"}`)

	calls := map[string]func(context.Context) (string, error){
		"execute": func(ctx context.Context) (string, error) {
			body, _, errMsg := handler.ExecuteWithAuthManager(ctx, "claude", "made-up", request, "")
			if errMsg != nil {
				if errMsg.StatusCode != http.StatusTooManyRequests {
					t.Errorf("status %d", errMsg.StatusCode)
				}
				return "", errMsg.Error
			}
			return string(body), nil
		},
		"stream": func(ctx context.Context) (string, error) {
			chunks, _, failures := handler.ExecuteStreamWithAuthManager(ctx, "claude", "made-up", request, "")
			if chunks == nil {
				return "", (<-failures).Error
			}
			var body string
			for chunk := range chunks {
				body += string(chunk)
			}
			return body, nil
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			host.lastPluginID, budget.asked, budget.models = "", nil, nil
			body, err := call(coreauth.WithBudgetKey(context.Background(), "swarm"))
			if denied, ok := errors.AsType[*coreauth.BudgetDenied](err); !ok || denied.Reason != coreauth.BudgetReasonPace || body != "" {
				t.Errorf("the refused key: %q %v", body, err)
			}
			if host.lastPluginID != "" || len(budget.asked) != 1 || budget.asked[0] != plugin {
				t.Errorf("plugin %q was called, the budget was asked about %v", host.lastPluginID, budget.asked)
			}
			if body, err = call(coreauth.WithBudgetKey(context.Background(), "prod")); err != nil || body == "" || host.lastPluginID != plugin {
				t.Errorf("another key: %q %v", body, err)
			}
			if !slices.Equal(budget.models, []string{"made-up", "made-up"}) {
				t.Errorf("the client asked for %q", budget.models)
			}
			if budget.open != 0 {
				t.Errorf("%d reservations stay open", budget.open)
			}
		})
	}
}
