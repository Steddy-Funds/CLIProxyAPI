package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
)

func TestTheManagementKeyGetsNoBudgetChange(t *testing.T) {
	const managementKey = "made-up-management-key"
	cfg := &proxyconfig.Config{}
	cfg.RemoteManagement.SecretKey = managementKey
	cfg.RemoteManagement.AllowRemote = true

	now := time.Now()
	block := proxyconfig.DefaultKeyBudgetsConfig()
	block.Keys = []proxyconfig.KeyBudgetKey{
		{Name: "product", Mode: proxyconfig.KeyBudgetModeFree},
		{Name: "manager", Mode: proxyconfig.KeyBudgetModeControl},
	}
	control := keybudget.NewControl(keybudget.Neighbours{}, keybudget.ControlDeps{})
	control.Apply(&block, now)
	control.Tick(now)
	server := budgetServerWith(t, true, cfg, WithKeyBudgetChanges(control, keybudget.NewEventFeed(nil, time.Now)))

	const body = `{"id":"1","op":"limits","state":"off","minutes":60,"reason":"r","thread":"t"}`
	for _, test := range []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"nobody", nil, http.StatusUnauthorized},
		{"the management key", map[string]string{"Authorization": "Bearer " + managementKey}, http.StatusUnauthorized},
		{"the management key in its own header", map[string]string{"X-Management-Key": managementKey}, http.StatusUnauthorized},
		{"both beside a reader's key", map[string]string{"Authorization": "Bearer " + productKey, "X-Management-Key": managementKey}, http.StatusForbidden},
		{"a reader who says it is the manager", map[string]string{"Authorization": "Bearer " + productKey, "X-Key-Name": "manager"}, http.StatusForbidden},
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
