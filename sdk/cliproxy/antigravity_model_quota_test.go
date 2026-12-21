package cliproxy

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type quotaRouteExecutor struct{ mockBatchTestExecutor }

func (e quotaRouteExecutor) Execute(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(req.Model)}, nil
}

func TestAntigravityModelQuotaPublication(t *testing.T) {
	t.Setenv("USE_AICODE", "false")
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	const model = "gemini-3.8-flash-tiered"
	const backup = "quota-test-backup"
	now := time.Now().Add(-2*antigravityCapabilityCacheTTL - time.Hour)
	oldNow, transport := antigravityNowFunc, http.DefaultTransport
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc, http.DefaultTransport = oldNow, transport })
	calls := 0
	body := `{"models":{"gemini-3.8-flash-tiered":{"quotaInfo":{"remainingFraction":0.05}}}}`
	http.DefaultTransport = antigravityReviewTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != antigravityModelsPath {
			t.Errorf("unexpected probe %q", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	cfg := &config.Config{ModelRouting: config.ModelRoutingConfig{Enabled: true, Routes: []config.ModelRoute{{
		Model: model, Fallbacks: []config.ModelRouteTarget{{Model: backup}},
	}}}}
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: manager}
	reg := GlobalModelRegistry()
	ctx := t.Context()
	auth, err := manager.Register(ctx, antigravityTestAuth("model-quota-publish", "https://catalog.invalid"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	other, errOther := manager.Register(ctx, &coreauth.Auth{ID: "quota-backup", Provider: "partner"})
	if errOther != nil {
		t.Fatal(errOther)
	}
	reg.RegisterClient(other.ID, other.Provider, []*ModelInfo{{ID: backup}})
	t.Cleanup(func() { reg.UnregisterClient(other.ID) })
	manager.RefreshSchedulerEntry(other.ID)
	for _, provider := range []string{auth.Provider, other.Provider} {
		manager.RegisterExecutor(quotaRouteExecutor{mockBatchTestExecutor{provider: provider}})
	}
	expect := func(want string) {
		t.Helper()
		resp, errExecute := manager.Execute(ctx, []string{auth.Provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if errExecute != nil || string(resp.Payload) != want {
			t.Fatalf("served %q, want %q (error %v)", resp.Payload, want, errExecute)
		}
	}
	apply := func(hints antigravityModelCapabilityHints, epoch uint64) {
		t.Helper()
		svc.applyAntigravityModelHints(ctx, auth, auth.Provider, hints, svc.antigravityCapabilityKey(auth), auth.RegistrationEpoch, epoch)
	}
	epoch := func() uint64 { return reg.ClientRegistrationEpoch(auth.ID) }

	// Delayed publication and repeated cache hits must retain the original age.
	_, old := svc.fetchAntigravityModelCapabilityHints(ctx, auth)
	if old.modelQuota[model].RemainingFraction != .05 || !old.updatedAt.Equal(now) {
		t.Fatalf("probe lost quota or observation time: %+v, %v", old.modelQuota, old.updatedAt)
	}
	now = time.Now()
	apply(old, epoch())
	expect(model)
	apply(svc.cachedAntigravityHints(auth), epoch())
	expect(model)

	// A rejected registry epoch must leave the new observation pending for retry.
	_, fresh := svc.fetchAntigravityModelCapabilityHints(ctx, auth)
	apply(fresh, epoch()+1)
	expect(model)
	apply(svc.cachedAntigravityHints(auth), epoch())
	expect(backup)
	without := fresh.clone()
	without.modelQuota = nil
	if !reflect.DeepEqual(buildCoreModelCatalogCapabilities(fresh), buildCoreModelCatalogCapabilities(without)) {
		t.Fatal("quota affected the KV catalog")
	}
	project, endpoint := coreauth.AntigravityProjectID(auth), effectiveAntigravityV1InternalEndpoint(auth)
	persisted := buildPersistedAntigravityCapabilityHintsValue(project, endpoint, fresh)
	restored, ok := parsePersistedAntigravityCapabilityHints(map[string]any{antigravityPersistedHintsMetaKey: persisted}, project, endpoint)
	if !ok || restored.modelQuota != nil {
		t.Fatal("restored catalog should have no quota")
	}

	// A cached or metadata-only publication cannot renew an expired observation.
	manager.SetAntigravityModelQuota(auth.ID, old.updatedAt, old.modelQuota)
	apply(svc.cachedAntigravityHints(auth), epoch())
	expect(model)
	resetAntigravityCapabilityCache()
	antigravityCapabilityMu.Lock()
	entry := seedAntigravityCapabilityCacheLocked(svc.antigravityCapabilityKey(auth), restored, fresh.routeFingerprint, "v1internal")
	antigravityCapabilityMu.Unlock()
	apply(entry.hints, epoch())
	expect(model)
	if calls != 2 {
		t.Fatalf("got %d catalog requests, want exactly two fetches", calls)
	}
}
