package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/budgets"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestTheManagementKeyGetsNoBudgetChange(t *testing.T) {
	const managementKey, managerKey, readerKey = "management-key", "manager-key", "reader-key"
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{managerKey, readerKey}}}
	cfg.RemoteManagement.SecretKey = managementKey
	cfg.RemoteManagement.AllowRemote = true
	server := newTestServerWithConfig(t, cfg)

	noon := time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return noon }
	block := proxyconfig.DefaultKeyBudgetsConfig()
	block.Keys = []proxyconfig.KeyBudgetKey{
		{Name: "production", Mode: proxyconfig.KeyBudgetModeFree},
		{Name: "manager", Mode: proxyconfig.KeyBudgetModeControl},
	}
	control := keybudget.NewControl(keybudget.Neighbours{}, keybudget.ControlDeps{})
	control.Apply(&block, noon)
	control.Tick(noon)
	changes := &budgets.Changes{
		Control: control, Feed: keybudget.NewEventFeed(nil, clock), Now: clock,
		Key: func(c *gin.Context) string {
			return map[string]string{managerKey: "manager"}[c.GetString("userApiKey")]
		},
	}
	changes.Routes(server.engine.Group("/v1", AuthMiddleware(server.accessManager)))

	const body = `{"id":"1","op":"limits","state":"off","minutes":60,"reason":"r","thread":"t"}`
	for _, test := range []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"nobody", nil, http.StatusUnauthorized},
		{"the management key", map[string]string{"Authorization": "Bearer " + managementKey}, http.StatusUnauthorized},
		{"the management key in its own header", map[string]string{"X-Management-Key": managementKey}, http.StatusUnauthorized},
		{"both beside a reader's key", map[string]string{"Authorization": "Bearer " + readerKey, "X-Management-Key": managementKey}, http.StatusForbidden},
		{"a reader who says it is the manager", map[string]string{"Authorization": "Bearer " + readerKey, "X-Key-Name": "manager"}, http.StatusForbidden},
		{"the manager, whose change can't be saved without a store", map[string]string{"Authorization": "Bearer " + managerKey}, http.StatusServiceUnavailable},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/budgets/changes", strings.NewReader(body))
		for name, value := range test.headers {
			request.Header.Set(name, value)
		}
		recorder := httptest.NewRecorder()
		server.engine.ServeHTTP(recorder, request)
		if recorder.Code != test.status {
			t.Errorf("%s: %d %s", test.name, recorder.Code, recorder.Body)
		}
	}
}
