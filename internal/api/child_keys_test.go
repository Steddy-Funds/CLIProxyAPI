package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/budgets"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type childAccess map[string]*coreauth.ChildKeyDenied

func (childAccess) Identifier() string { return "made-up" }

func (a childAccess) Authenticate(_ context.Context, r *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	key := r.Header.Get("Authorization")[len("Bearer "):]
	if denied := a[key]; denied != nil {
		return nil, &sdkaccess.AuthError{Code: sdkaccess.AuthErrorCodeDenied, Message: denied.Error(), StatusCode: denied.StatusCode(), Cause: denied}
	}
	result := &sdkaccess.Result{Provider: "made-up", Principal: productKey}
	if key == "a-child" {
		result.Metadata = map[string]string{keybudget.ChildKeyMetadata: "child-1"}
	}
	return result, nil
}

func TestARefusedChildKeyIsToldApartOnEveryRoute(t *testing.T) {
	server := budgetServer(t, true)
	denials := childAccess{"ended": coreauth.NewChildKeyEnded(), "unknown": coreauth.NewChildKeyUnknown()}
	server.accessManager.SetProviders([]sdkaccess.Provider{denials})
	for key, denied := range denials {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/v1/messages"}, {http.MethodPost, "/v1/chat/completions"}, {http.MethodPost, "/v1/responses"},
			{http.MethodGet, "/v1/models"}, {http.MethodGet, "/v1/budgets"}, {http.MethodPost, "/v1/live"}, {http.MethodPost, "/backend-api/codex/responses"},
		} {
			answer := answerTo(server, route.method, route.path, key)
			body := ojson.ParseBytes(answer.Body.Bytes())
			if answer.Code != http.StatusUnauthorized || body.Get("error.code").String() != denied.ErrorCode() || body.Get("error.message").String() != denied.Error() || body.Get("error.type").String() != "authentication_error" {
				t.Errorf("%s with an %s key: %d %s", route.path, key, answer.Code, answer.Body)
			}
		}
	}
}

func TestAChildKeyReadsNothingOfItsParentsBudget(t *testing.T) {
	server := budgetServer(t, true)
	server.accessManager.SetProviders([]sdkaccess.Provider{childAccess{}})
	routes := 0
	for _, route := range server.engine.Routes() {
		if !budgets.Allowed(route.Path) {
			continue
		}
		routes++
		path := strings.ReplaceAll(route.Path, ":id", "x")
		refused := answerTo(server, route.Method, path, "a-child")
		if code := ojson.ParseBytes(refused.Body.Bytes()).Get("error.code").String(); refused.Code != http.StatusForbidden || code != "child_key_not_allowed" || refused.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s with a child key: %d %v %s", route.Method, path, refused.Code, refused.Header(), refused.Body)
		}
		if answer := answerTo(server, route.Method, path, "its-parent"); strings.Contains(answer.Body.String(), "child_key_not_allowed") || answer.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s with the parent's key: %d %v %s", route.Method, path, answer.Code, answer.Header(), answer.Body)
		}
	}
	if routes < 6 {
		t.Errorf("only %d routes under %s", routes, budgets.Path)
	}
}

func TestAChildsCallIsItsParentsToEverythingButTheCap(t *testing.T) {
	server := budgetServer(t, true)
	server.accessManager.SetProviders([]sdkaccess.Provider{childAccess{}})
	type identity struct{ child, budgetKey, apiKey string }
	seen := map[string]identity{}
	server.engine.GET("/test-child", server.authMiddleware(), func(c *gin.Context) {
		ctx, cancel := server.handlers.GetContextWithCancel(nil, c, context.Background())
		defer cancel()
		seen[c.GetHeader("Authorization")] = identity{coreauth.ChildFromContext(ctx), coreauth.BudgetKeyFromContext(ctx), coreusage.APIKeyFromContext(ctx)}
	})
	for key, child := range map[string]string{"a-child": "child-1", "no-child": ""} {
		answerTo(server, http.MethodGet, "/test-child", key)
		if got, want := seen["Bearer "+key], (identity{child, "product", productKey}); got != want {
			t.Errorf("%s: %+v, want %+v", key, got, want)
		}
	}
}

func TestEachTurnOfAChildsWebsocketIsACallOfItsOwn(t *testing.T) {
	server := budgetServer(t, true)
	upgrade, _ := coreauth.WithChildCall(context.Background(), "child-1")
	turn, err := server.settleWebsocketTurn(upgrade, productKey, http.Header{}, nil)
	if err != nil || turn == upgrade || coreauth.ChildFromContext(turn) != "child-1" || coreauth.BudgetKeyFromContext(turn) != "product" {
		t.Errorf("error %v, child %q, key %q", err, coreauth.ChildFromContext(turn), coreauth.BudgetKeyFromContext(turn))
	}
	if turn, err = server.settleWebsocketTurn(context.Background(), productKey, http.Header{}, nil); err != nil || coreauth.ChildFromContext(turn) != "" {
		t.Errorf("error %v, a child %q out of nowhere", err, coreauth.ChildFromContext(turn))
	}
}

type countingCap struct{ admitted, ended int }

func (c *countingCap) AdmitChild(context.Context, string, string, []string, time.Time) (func(), *coreauth.ChildKeyDenied) {
	c.admitted++
	return func() { c.ended++ }, nil
}

func TestAChildsCallEndsWithItsRequest(t *testing.T) {
	server := budgetServer(t, true)
	server.accessManager.SetProviders([]sdkaccess.Provider{childAccess{}})
	calls := &countingCap{}
	server.handlers.AuthManager.SetChildBudget(calls)
	var during countingCap
	server.engine.GET("/test-child", server.authMiddleware(), func(c *gin.Context) {
		if err := server.handlers.AuthManager.AdmitPluginExecutor(c.Request.Context(), "some-plugin"); err != nil {
			t.Error(err)
		}
		during = *calls
	})
	answerTo(server, http.MethodGet, "/test-child", "a-child")
	if during != (countingCap{1, 0}) || *calls != (countingCap{1, 1}) {
		t.Errorf("during the request %+v, after it %+v", during, *calls)
	}
}

func TestATurnIsAdmittedAlsoWhenTheUpgradeWas(t *testing.T) {
	server := budgetServer(t, true)
	calls := &countingCap{}
	server.handlers.AuthManager.SetChildBudget(calls)
	ctx, _ := coreauth.WithChildCall(context.Background(), "child-1")
	for turn := 1; turn <= 3; turn++ {
		if err := server.handlers.AuthManager.AdmitPluginExecutor(ctx, "some-plugin"); err != nil || calls.admitted != turn {
			t.Fatalf("turn %d: error %v, admitted %d times", turn, err, calls.admitted)
		}
		var err error
		if ctx, err = server.settleWebsocketTurn(ctx, productKey, http.Header{}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAChildKeyCantOpenTheRelaysWebsocket(t *testing.T) {
	server := budgetServer(t, true)
	server.accessManager.SetProviders([]sdkaccess.Provider{childAccess{}})
	server.wsAuthEnabled.Store(true)
	opened := 0
	server.AttachWebsocketRoute("/test-relay", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		opened++
		w.WriteHeader(http.StatusNoContent)
	}))
	refused := answerTo(server, http.MethodGet, "/test-relay", "a-child")
	if code := ojson.ParseBytes(refused.Body.Bytes()).Get("error.code").String(); refused.Code != http.StatusForbidden || code != "child_key_not_allowed" || opened != 0 {
		t.Errorf("a child key: %d %s, opened %d", refused.Code, refused.Body, opened)
	}
	if answer := answerTo(server, http.MethodGet, "/test-relay", "its-parent"); answer.Code != http.StatusNoContent || opened != 1 {
		t.Errorf("another key: %d %s, opened %d", answer.Code, answer.Body, opened)
	}
}
