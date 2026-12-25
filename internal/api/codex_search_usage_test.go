package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type disconnectingBody struct{ disconnect context.CancelFunc }

func (b disconnectingBody) Read([]byte) (int, error) {
	b.disconnect()
	return 0, context.Canceled
}

func (disconnectingBody) Close() error { return nil }

func TestCodexAlphaSearchLeavesOneUsageRecord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		leaves   bool
		wantCode int
		want     usagetest.Record
	}{
		{"success", http.StatusOK, `{"results":[]}`, false, http.StatusOK, usagetest.Record{}},
		{"success that reports usage", http.StatusOK, `{"results":[],"usage":{"input_tokens":10,"output_tokens":5}}`, false, http.StatusOK, usagetest.Record{Input: 10, Output: 5}},
		{"upstream error", http.StatusTooManyRequests, `{"error":"slow down"}`, false, http.StatusTooManyRequests, usagetest.Record{Failed: true}},
		{"client leaves", http.StatusOK, "", true, 0, usagetest.Record{Failed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			executor := &codexSearchCaptureExecutor{statuses: []int{tc.status}, responseBody: io.NopCloser(strings.NewReader(tc.body))}
			if tc.leaves {
				executor.responseBody = disconnectingBody{disconnect}
			}
			ledger := usagetest.NewLedger(t)
			ledger.ClientKey = "test-key"
			server := newTestServer(t)
			server.handlers.AuthManager.RegisterExecutor(executor)
			if _, errRegister := server.handlers.AuthManager.Register(context.Background(), &auth.Auth{
				ID: ledger.AuthID, Provider: "codex", Status: auth.StatusActive,
				Metadata: map[string]any{"access_token": "codex-token"},
			}); errRegister != nil {
				t.Fatalf("register Codex auth: %v", errRegister)
			}

			request := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"query":"hi"}`)).WithContext(ctx)
			request.Header.Set("Authorization", "Bearer test-key")
			recorder := httptest.NewRecorder()
			server.engine.ServeHTTP(recorder, request)

			if !tc.leaves && (recorder.Code != tc.wantCode || recorder.Body.String() != tc.body) {
				t.Errorf("client got %d %q, want %d %q", recorder.Code, recorder.Body.String(), tc.wantCode, tc.body)
			}
			ledger.Expect(t, tc.want)
		})
	}
}
