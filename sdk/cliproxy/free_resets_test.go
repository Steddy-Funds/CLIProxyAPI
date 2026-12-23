package cliproxy

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const freeResetModel = "claude-opus-5-5"

// freeResetUpstream serves every login and answers its usage read.
type freeResetUpstream struct {
	coreauth.ProviderExecutor
	left      atomic.Bool // whether login "has" still has its free reset
	redeeming atomic.Bool
}

func (*freeResetUpstream) Identifier() string { return "claude" }

func (*freeResetUpstream) Execute(_ context.Context, auth *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (u *freeResetUpstream) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		u.redeeming.Store(true)
	}
	left := "0"
	if auth.ID == "has" && u.left.Load() {
		left = "1"
	}
	body := `{"five_hour":null,"seven_day":{"utilization":95,"resets_at":"` + time.Now().Add(72*time.Hour).Format(time.RFC3339) + `"},
		"cedar_ember":{"eligible":true,"grants":[{"id":"grant-a","clears":["seven_day"],"resets_left":` + left + `,"ends_at":null,"paused":false,"usable_now":true}]}}`
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Two logins with 5% of their week left, and a third with plenty but a lower priority.
// Only a free reset the poller read makes routing use one of the first two.
func TestRoutingUsesUpALoginWithAFreeReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &freeResetUpstream{}
		upstream.left.Store(true)
		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		manager.RegisterExecutor(upstream)
		for id, login := range map[string]struct{ used, priority string }{"has": {"0.95", "20"}, "none": {"0.95", "30"}, "plenty": {"0.10", "10"}} {
			registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: freeResetModel}})
			defer registry.GetGlobalRegistry().UnregisterClient(id)
			if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID: id, Provider: "claude", Status: coreauth.StatusActive,
				Attributes: map[string]string{"priority": login.priority},
				Metadata:   map[string]any{"type": "claude", "email": id + "@example.com", "access_token": "test-token"},
				Quota: coreauth.QuotaState{ObservedAt: time.Now().Add(-time.Hour), Signals: map[string]string{
					"Anthropic-Ratelimit-Unified-7d-Utilization": login.used,
					"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10),
				}},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		cfg := &config.Config{}
		cfg.AuthDir = t.TempDir()
		cfg.ModelRouting.Enabled = true
		cfg.ModelRouting.Routes = []config.ModelRoute{{Model: freeResetModel}}
		manager.SetConfig(cfg)
		s := &Service{coreManager: manager}
		s.usageHistory = s.newUsageHistory()
		defer func() {
			if errShutdown := s.usageHistory.Shutdown(context.Background()); errShutdown != nil {
				t.Error(errShutdown)
			}
		}()
		wantServed := func(when, want string) {
			t.Helper()
			resp, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: freeResetModel}, cliproxyexecutor.Options{})
			if errExecute != nil {
				t.Fatalf("%s: %v", when, errExecute)
			}
			if got := string(resp.Payload); got != want {
				t.Fatalf("%s: served by %q, want %q", when, got, want)
			}
		}
		poll := func() {
			time.Sleep(5*time.Minute + 30*time.Second)
			synctest.Wait()
		}

		s.applyUsageHistoryConfig(cfg)
		wantServed("history off", "plenty")
		cfg.UsageHistory.Enabled = true
		s.applyUsageHistoryConfig(cfg)
		wantServed("not read yet", "plenty")
		poll()
		wantServed("free reset read", "has")
		upstream.left.Store(false)
		poll()
		wantServed("free reset redeemed", "plenty")
		upstream.left.Store(true)
		poll()
		wantServed("another free reset", "has")
		cfg.UsageHistory.Enabled = false
		s.applyUsageHistoryConfig(cfg)
		wantServed("history turned off", "plenty")
		if upstream.redeeming.Load() {
			t.Fatal("the poller sent something other than a read")
		}
	})
}
