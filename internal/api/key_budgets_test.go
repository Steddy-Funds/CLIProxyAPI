package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/MoeForge/moego/regexp"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/budgets"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	productKey = "made-up-product-key"
	managerKey = "made-up-manager-key"
)

func budgetServer(t *testing.T, withBlock bool) *Server {
	t.Helper()
	return budgetServerWith(t, withBlock, &proxyconfig.Config{})
}

func budgetServerWith(t *testing.T, withBlock bool, cfg *proxyconfig.Config, opts ...ServerOption) *Server {
	t.Helper()
	names := filepath.Join(t.TempDir(), "key-names.json")
	hash := func(key string) string {
		sum := sha256.Sum256([]byte(key))
		return hex.EncodeToString(sum[:])
	}
	content := `{"version":1,"names":{"` + hash(productKey) + `":"product","` + hash(managerKey) + `":"manager"}}`
	if err := os.WriteFile(names, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	counting := keybudget.New(keybudget.Deps{})
	if withBlock {
		block := proxyconfig.DefaultKeyBudgetsConfig()
		block.NamesFile = names
		block.Keys = []proxyconfig.KeyBudgetKey{
			{Name: "product", Mode: proxyconfig.KeyBudgetModeFree, SubagentsAs: "swarm"},
			{Name: "swarm", Mode: proxyconfig.KeyBudgetModeLimited},
			{Name: "manager", Mode: proxyconfig.KeyBudgetModeControl},
		}
		counting.Apply(&block)
	}
	t.Cleanup(func() { counting.Shutdown(context.Background()) })
	cfg.SDKConfig, cfg.WebsocketAuth = sdkconfig.SDKConfig{APIKeys: []string{productKey, managerKey}}, true
	server := newTestServerWithConfig(t, cfg, append(opts, WithKeyBudgets(counting))...)
	server.accessManager.SetFirst(counting.ChildAccess())
	server.AttachWebsocketRoute("/v1/ws", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	return server
}

func answerTo(server *Server, method, path, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, request)
	return recorder
}

func TestNoRouteLetsAClientKeyStandInForAnUnknownChildKey(t *testing.T) {
	server := budgetServer(t, true)
	parameter := regexp.MustCompile(`[:*][a-z_A-Z]+`)
	var open []string
	refused := 0
	for _, route := range server.engine.Routes() {
		request := httptest.NewRequest(route.Method, parameter.ReplaceAllString(route.Path, "x"), strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+productKey)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Api-Key", keybudget.ChildKeyPrefix+strings.Repeat("0", 32))
		answer := httptest.NewRecorder()
		server.engine.ServeHTTP(answer, request)
		if answer.Code == http.StatusUnauthorized && ojson.GetBytes(answer.Body.Bytes(), "error.code").String() == "child_key_unknown" {
			refused++
			continue
		}
		open = append(open, route.Method+" "+route.Path)
	}
	pagesThatTakeNoClientKey := []string{
		"GET /", "GET /anthropic/callback", "GET /antigravity/callback", "GET /callback", "GET /codex/callback",
		"GET /devin/callback", "GET /google-ultra/callback", "GET /healthz", "GET /management.html", "HEAD /healthz",
	}
	if slices.Sort(open); refused == 0 || !slices.Equal(open, sorted(pagesThatTakeNoClientKey)) {
		t.Errorf("%d refused, not refused:\n%s", refused, strings.Join(open, "\n"))
	}
}

func TestControlKeyMayCallNothingButItsEndpoints(t *testing.T) {
	server := budgetServer(t, true)
	parameter := regexp.MustCompile(`[:*][a-z_A-Z]+`)
	var open []string
	refused := 0
	for _, route := range server.engine.Routes() {
		path := parameter.ReplaceAllString(route.Path, "x")
		answer := answerTo(server, route.Method, path, managerKey)
		if answer.Code == http.StatusForbidden && ojson.GetBytes(answer.Body.Bytes(), "error.code").String() == keybudget.CodeControlKey {
			refused++
			continue
		}
		open = append(open, route.Method+" "+route.Path)
	}
	slices.Sort(open)
	pagesThatTakeNoClientKey := []string{
		"GET /", "GET /anthropic/callback", "GET /antigravity/callback", "GET /callback", "GET /codex/callback",
		"GET /devin/callback", "GET /google-ultra/callback", "GET /healthz", "GET /management.html", "HEAD /healthz",
	}
	itsEndpoints := []string{
		"GET " + budgets.Path, "GET " + budgets.Path + "/events", "GET " + budgets.Path + "/forecast",
		"POST " + budgets.Path + "/changes", "GET " + budgets.Path + "/keys", "PUT " + budgets.Path + "/keys/:id",
	}
	if want := append(pagesThatTakeNoClientKey, itsEndpoints...); refused == 0 || !slices.Equal(open, sorted(want)) {
		t.Errorf("%d refused, not refused:\n%s", refused, strings.Join(open, "\n"))
	}
}

func sorted(list []string) []string {
	slices.Sort(list)
	return list
}

func TestStatusAnswersEachKeyForItself(t *testing.T) {
	server := budgetServer(t, true)
	for key, want := range map[string]string{productKey: `{"key":"product","role":"reader"}`, managerKey: `{"key":"manager","role":"manager"}`} {
		answer := answerTo(server, http.MethodGet, budgets.Path, key)
		if answer.Code != http.StatusOK || ojson.GetBytes(answer.Body.Bytes(), "you").Raw != want || answer.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%d %s", answer.Code, answer.Body.String())
		}
	}
	if answer := answerTo(server, http.MethodGet, budgets.Path, "not-a-key"); answer.Code != http.StatusUnauthorized {
		t.Errorf("an unknown key: %d %s", answer.Code, answer.Body.String())
	}
}

func TestWithoutABlockEveryKeyIsServedAsBefore(t *testing.T) {
	server := budgetServer(t, false)
	for _, key := range []string{productKey, managerKey} {
		if answer := answerTo(server, http.MethodGet, "/v1/models", key); answer.Code != http.StatusOK {
			t.Errorf("models: %d %s", answer.Code, answer.Body.String())
		}
		if answer := answerTo(server, http.MethodGet, budgets.Path, key); answer.Body.String() != `{"version":1,"enabled":false}` {
			t.Errorf("status: %s", answer.Body.String())
		}
	}
}

func TestMiddlewareNamesTheCallForWhatRunsAfterIt(t *testing.T) {
	server := budgetServer(t, true)
	var seen string
	server.engine.GET("/test-key-name", server.authMiddleware(), func(c *gin.Context) {
		ctx, cancel := server.handlers.GetContextWithCancel(nil, c, context.Background())
		defer cancel()
		seen = coreauth.BudgetKeyFromContext(ctx)
	})
	for agent, want := range map[string]string{"": "product", "a1b2": "swarm"} {
		request := httptest.NewRequest(http.MethodGet, "/test-key-name", nil)
		request.Header.Set("X-Api-Key", productKey)
		request.Header.Set("X-Claude-Code-Agent-Id", agent)
		server.engine.ServeHTTP(httptest.NewRecorder(), request)
		if seen != want {
			t.Errorf("agent %q is booked on %q, want %q", agent, seen, want)
		}
	}
}

func TestControlKeyOpensNoWebsocketAndNoTunnel(t *testing.T) {
	server := budgetServer(t, true)
	gateway := httptest.NewServer(server.engine)
	defer gateway.Close()
	address := "ws" + strings.TrimPrefix(gateway.URL, "http")
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses", "/v1/realtime?model=x", "/v1/tunnel?role=server&uuid=u&name=n&type=default-server", "/v1/ws"} {
		_, response, err := websocket.DefaultDialer.Dial(address+path, http.Header{"Authorization": {"Bearer " + managerKey}})
		if err == nil || response == nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %v %v", path, response, err)
		}
	}
	for _, credential := range []http.Header{{"X-Api-Key": {managerKey}}, {"X-Goog-Api-Key": {managerKey}}, {"X-Api-Key": {managerKey}, "Authorization": {"Bearer " + productKey}}} {
		_, response, err := websocket.DefaultDialer.Dial(address+"/v1/tunnel?role=server&uuid=u&name=n&type=default-server", credential)
		if err == nil || response == nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("tunnel: %v %v", response, err)
		}
	}
}
