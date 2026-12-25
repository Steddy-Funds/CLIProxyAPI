package cliproxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func init() { claudeResetsBaseURL = nowhere }

func TestNoTestCanReachARealRedeemAddress(t *testing.T) {
	service := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
	req, err := http.NewRequest(http.MethodGet, service.keyBudgetRedeemDeps(service.newKeyBudgets()).BaseURL, nil)
	if err != nil || !net.ParseIP(req.URL.Hostname()).IsLoopback() {
		t.Fatalf("a test process would redeem at %v, %v", req, err)
	}
}

func TestTheOrganizationComesFromWhereALoginKeepsIt(t *testing.T) {
	for name, c := range map[string]struct {
		login coreauth.Auth
		want  string
	}{
		"its file":     {coreauth.Auth{Metadata: map[string]any{"organization_uuid": " org-1 "}}, "org-1"},
		"its settings": {coreauth.Auth{Attributes: map[string]string{"organization_uuid": "org-2"}}, "org-2"},
		"its storage":  {coreauth.Auth{Storage: &claude.ClaudeTokenStorage{OrganizationUUID: "org-3"}}, "org-3"},
		"nowhere":      {coreauth.Auth{Metadata: map[string]any{"organization_uuid": 7}}, ""},
	} {
		if got := claudeOrganizationOf(&c.login); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestTheClaudeClientSendsARedemptionOnce(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"signed out":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"too many":    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
		"bad gateway": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"repeat it": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
		},
		"cut": func(w http.ResponseWriter, _ *http.Request) {
			if connection, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = connection.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var posts, signedIn atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					return
				}
				posts.Add(1)
				if r.Header.Get("Authorization") == "Bearer made-up-token" {
					signedIn.Add(1)
				}
				answer(w, r)
			}))
			defer server.Close()
			service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
			service.coreManager.RegisterExecutor(executor.NewClaudeExecutor(service.cfg))
			if _, err := service.coreManager.Register(context.Background(), &coreauth.Auth{
				ID: "login", Provider: "claude", Metadata: map[string]any{"access_token": "made-up-token", "organization_uuid": "org-1"},
			}); err != nil {
				t.Fatal(err)
			}
			login, ok := service.keyBudgetRedeemDeps(service.newKeyBudgets()).Login("login")
			if !ok || login.Organization != "org-1" {
				t.Fatalf("got %+v, %v", login, ok)
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				req, err := http.NewRequestWithContext(ctx, method, server.URL+"/reset", bytes.NewReader([]byte(`{}`)))
				if err != nil {
					t.Fatal(err)
				}
				req.GetBody = nil
				if resp, errDo := login.Do(ctx, req); errDo == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				cancel()
			}
			if posts.Load() != 1 || signedIn.Load() != 1 {
				t.Errorf("the endpoint got %d posts, %d signed in, want 1", posts.Load(), signedIn.Load())
			}
		})
	}
}
