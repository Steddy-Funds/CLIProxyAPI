package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type emptyClaudeLogin struct {
	mu                      sync.Mutex
	refilled                bool
	resets                  time.Time
	served, refused, claims int
	claiming, shuttingDown  chan struct{}
}

func (l *emptyClaudeLogin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = io.Copy(io.Discard, r.Body)
	resets := l.resets.Format(time.RFC3339)
	switch {
	case strings.HasSuffix(r.URL.Path, "/usage") && l.refilled:
		_, _ = fmt.Fprintf(w, `{"seven_day":{"utilization":0,"resets_at":%q}}`, resets)
	case strings.HasSuffix(r.URL.Path, "/usage"):
		_, _ = fmt.Fprintf(w, `{"seven_day":{"utilization":100,"resets_at":%q},"cedar_ember":{"eligible":true,"next_grant_id":"grant-1","grants":[{"id":"grant-1","resets_left":1,"usable_now":true,"clears":["five_hour","seven_day"]}]}}`, resets)
	case strings.HasSuffix(r.URL.Path, "/reset_rate_limits"):
		l.claims++
		close(l.claiming)
		<-l.shuttingDown
		l.refilled = true
		_, _ = io.WriteString(w, `{"result":"reset"}`)
	case l.refilled:
		l.served++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, claudeAnswer)
	default:
		l.refused++
		w.Header().Set("Retry-After", "432000")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "1.0")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", fmt.Sprint(l.resets.Unix()))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"weekly limit"}}`)
	}
}

func redemptionsOnDisk(t *testing.T) string {
	t.Helper()
	feed := keybudget.NewEventFeed(keybudget.NewKV(nil), time.Now)
	if err := feed.Flush(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	page, err := feed.Page("", 10, func(event keybudget.Event) bool { return event.Kind == keybudget.EventRedemption }, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	for _, event := range page.Events {
		told = append(told, event.Reason)
	}
	return strings.Join(told, " ")
}

func TestANitroKeysRetryGetsThroughOnTheRefilledLogin(t *testing.T) {
	const model = "claude-opus-5-5"
	if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvstore.ConfigureLocal(false, "") })

	now := time.Now()
	upstream := &emptyClaudeLogin{resets: now.Add(120 * time.Hour).UTC().Truncate(time.Second), claiming: make(chan struct{}), shuttingDown: make(chan struct{})}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	claudeResetsBaseURL = server.URL
	t.Cleanup(func() { claudeResetsBaseURL = nowhere })

	cfg := &config.Config{}
	service := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	service.coreManager.SetConfig(cfg)
	service.coreManager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	registry.GetGlobalRegistry().RegisterClient("nitro-login", "claude", []*ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("nitro-login") })
	if _, err := service.coreManager.Register(context.Background(), &coreauth.Auth{
		ID: "nitro-login", Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"base_url": server.URL},
		Metadata:   map[string]any{"access_token": "made-up-token", "organization_uuid": "org-1"},
	}); err != nil {
		t.Fatal(err)
	}
	service.keyBudgets = service.newKeyBudgets()
	block := config.DefaultKeyBudgetsConfig()
	block.Enforce, block.NamesFile = config.KeyBudgetEnforceOn, filepath.Join(t.TempDir(), "names.json")
	block.Keys = []config.KeyBudgetKey{{Name: "sprint", Mode: config.KeyBudgetModeNitro}}
	service.keyBudgets.Apply(&block)
	service.keyBudgetGate.SetConfig(service.keyBudgets.Block())
	service.keyBudgetGate.SetControls(keybudget.NoControls{Keys: block.Keys})
	service.coreManager.SetKeyBudget(service.keyBudgetGate)
	service.setKeyBudgetLevels([]keybudget.LoginLevels{{
		AuthID: "nitro-login", Index: "index-1", Provider: "claude", Masked: "n…@example.com", ReadAt: now,
		Levels:          []keybudget.Level{{Window: keybudget.Window7d, Used: 100, ResetsAt: upstream.resets}},
		FreeResetsKnown: true, FreeResets: 1,
	}})

	call := func() error {
		body := []byte(`{"model":"` + model + `","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`)
		_, errCall := service.coreManager.Execute(coreauth.WithBudgetKey(context.Background(), "sprint"), []string{"claude"},
			cliproxyexecutor.Request{Model: model, Payload: body, Format: sdktranslator.FormatClaude},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body})
		return errCall
	}
	if call() == nil {
		t.Fatal("an empty login served")
	}
	select {
	case <-upstream.claiming:
	case <-time.After(30 * time.Second):
		t.Fatal("the free reset was never redeemed")
	}
	service.keyBudgetsCounting.Store(true)
	close(upstream.shuttingDown)
	service.flushKeyBudgetsBeforeStoreCloses()
	if told := redemptionsOnDisk(t); told != "attempted worked" {
		t.Errorf("after a shutdown during a redemption the feed on disk has %q", told)
	}
	if err := call(); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.claims != 1 || upstream.served != 1 || upstream.refused != 1 {
		t.Errorf("%d claims, %d served, %d refused, want one of each", upstream.claims, upstream.served, upstream.refused)
	}
	login, _ := service.coreManager.GetByID("nitro-login")
	if login.Quota.Exceeded {
		t.Errorf("the refilled login is still cooling down: %+v", login.Quota)
	}
}
