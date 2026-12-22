package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/managementv8"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestManagementV8UsageHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	lines := `{"seq":1,"at":"2026-01-05T12:00:00Z","kind":"reading","login":"a@example.com","provider":"claude","auth":"a","windows":[{"name":"7d","used_percent":0}]}
{"seq":2,"at":"2026-01-05T13:00:00Z","kind":"gap","login":"b@example.com","provider":"codex","auth":"b","reason":"http_429"}
`
	if errWrite := os.WriteFile(filepath.Join(dir, "usage-history-abc-000000000001.jsonl"), []byte(lines), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	recorder := usagehistory.NewRecorder(usagehistory.Deps{Auths: manager.List, Do: manager.HttpRequest})
	defer func() {
		if errShutdown := recorder.Shutdown(context.Background()); errShutdown != nil {
			t.Error(errShutdown)
		}
	}()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("remote-management: {secret-key: test-password}\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := management.NewHandler(cfg, cfgPath, manager)
	h.SetLocalPassword("test-password")
	v8 := managementv8.NewHandler(manager)
	v8.SetUsageHistory(recorder)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h, mgmtV8: v8}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	type answer struct {
		Enabled   bool                  `json:"enabled"`
		Log       string                `json:"log"`
		Next      uint64                `json:"next"`
		Truncated bool                  `json:"truncated"`
		Records   []usagehistory.Record `json:"records"`
	}
	get := func(query, password string) (int, answer) {
		req := httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/history"+query, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+password)
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		var got answer
		if rec.Code == http.StatusOK {
			if errDecode := json.Unmarshal(rec.Body.Bytes(), &got); errDecode != nil {
				t.Fatal(errDecode)
			}
		}
		return rec.Code, got
	}

	if code, got := get("", "test-password"); code != http.StatusOK || got.Enabled || got.Records == nil {
		t.Fatalf("off: %d %+v", code, got)
	}
	recorder.Apply(&usagehistory.Settings{Dir: dir, MaxBytes: 1 << 20, Interval: time.Hour})
	for {
		if _, errQuery := recorder.Query(usagehistory.Query{}); errQuery == nil {
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("the log never opened")
		}
	}
	if code, _ := get("", "wrong"); code == http.StatusOK {
		t.Fatal("answered without the management key")
	}
	for query, want := range map[string]int{
		"": 2, "?limit=1": 1, "?after=1": 1, "?login=a@example.com": 1, "?kind=gap": 1, "?kind=gap,reading": 2, "?kind=reset&kind=limit": 0,
		"?since=2026-01-05T12:30:00Z": 1, "?until=2026-01-05T12:30:00Z": 1,
	} {
		code, got := get(query, "test-password")
		if code != http.StatusOK || !got.Enabled || got.Log != "abc" || len(got.Records) != want || got.Truncated != (query == "?limit=1") {
			t.Errorf("%q: %d %+v, want %d records", query, code, got, want)
		}
	}
	for _, query := range []string{"?since=yesterday", "?kind=secret", "?limit=0", "?limit=99999", "?after=-1"} {
		if code, _ := get(query, "test-password"); code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", query, code)
		}
	}
}
