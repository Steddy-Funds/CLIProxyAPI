package musecode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestRelayLeavesOneUsageRecordPerAttempt(t *testing.T) {
	failed := usagetest.Record{Failed: true}
	for _, tc := range []struct {
		name, method, path string
		replies            []int
		body               string
		want               []usagetest.Record
	}{
		{"search", http.MethodPost, "/muse-code/search", []int{200}, `{"results":[]}`, []usagetest.Record{{}}},
		{"search that reports usage", http.MethodPost, "/muse-code/search", []int{200}, `{"results":[],"usage":{"input_tokens":10,"output_tokens":5}}`, []usagetest.Record{{Input: 10, Output: 5}}},
		{"page fetch", http.MethodPost, "/muse-code/browser_open", []int{200}, `{"content":"hi"}`, []usagetest.Record{{}}},
		{"upstream error", http.MethodPost, "/muse-code/search", []int{400}, `{"error":"bad query"}`, []usagetest.Record{failed}},
		{"key refreshed after a 401", http.MethodPost, "/muse-code/search", []int{401, 200}, `{"results":[]}`, []usagetest.Record{failed, {}}},
		{"client leaves", http.MethodPost, "/muse-code/search", []int{0}, "", []usagetest.Record{failed}},
		{"configuration", http.MethodGet, "/muse-code/config", []int{200}, `{"ok":true}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := int(calls.Add(1))
				if n > len(tc.replies) {
					t.Errorf("unexpected upstream call %d", n)
					return
				}
				status := tc.replies[n-1]
				if status == 0 {
					disconnect()
					<-r.Context().Done()
					return
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"api_key":"fresh-key","base_url":"`+upstream.URL+`/v1"}`)
			}))
			defer mint.Close()
			t.Setenv("META_MINT_URL", mint.URL)

			ledger := usagetest.NewLedger(t)
			cfg := &config.Config{}
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor.NewMetaExecutor(cfg))
			registerMetaTestCred(t, manager, &auth.Auth{
				ID: ledger.AuthID, Provider: "meta", Status: auth.StatusActive,
				Metadata:   map[string]any{"type": "meta", "access_token": "stale-key", "api_key": "stale-key", "dca_token": "dca:valid", "base_url": upstream.URL + "/v1"},
				Attributes: map[string]string{"api_key": "stale-key", "base_url": upstream.URL + "/v1"},
			}, "muse-wonder-1.0")

			handler := NewHandler(manager, cfg)
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("userApiKey", usagetest.ClientKey) })
			router.Any("/muse-code/*path", handler.Handle)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"query":"hi"}`)).WithContext(ctx))
			if last := tc.replies[len(tc.replies)-1]; last != 0 && (recorder.Code != last || recorder.Body.String() != tc.body) {
				t.Errorf("client got %d %q, want %d %q", recorder.Code, recorder.Body.String(), last, tc.body)
			}
			ledger.Expect(t, tc.want...)
		})
	}
}
