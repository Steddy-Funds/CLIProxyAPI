package usagehistory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Every read must leave through the configured proxy, as inference does.
func TestReadsLeaveThroughTheConfiguredProxy(t *testing.T) {
	var mu sync.Mutex
	var targets []string
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		mu.Lock()
		targets = append(targets, req.Method+" "+req.Host)
		mu.Unlock()
		http.Error(rw, "refused", http.StatusForbidden)
	}))
	defer proxy.Close()

	cfg := &config.Config{}
	cfg.ProxyURL = proxy.URL
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	manager.RegisterExecutor(executor.NewCodexExecutor(cfg))
	manager.RegisterExecutor(executor.NewAntigravityExecutor(cfg))
	for _, provider := range []string{"claude", "codex", "antigravity"} {
		auth := login(provider, provider)
		auth.Metadata["expired"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
		if _, errRegister := manager.Register(coreauth.WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	w := newWorld()
	w.now = time.Now()
	p := w.open(t, t.TempDir())
	p.deps.Auths, p.deps.Do = manager.List, manager.HttpRequest
	p.poll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	slices.Sort(targets)
	targets = slices.Compact(targets)
	want := []string{"CONNECT antigravity.example:443", "CONNECT api.anthropic.com:443", "CONNECT chatgpt.com:443"}
	if !slices.Equal(targets, want) {
		t.Fatalf("proxy saw %v, want %v", targets, want)
	}
	if gaps := all(t, p.store, KindGap); len(gaps) != 3 {
		t.Fatalf("gaps = %+v", gaps)
	}
}
