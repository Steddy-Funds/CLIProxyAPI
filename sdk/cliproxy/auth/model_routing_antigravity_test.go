package auth

import (
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestModelRoutingAntigravityPerCatalogModel(t *testing.T) {
	const (
		neon    = "gemini-4-neon"
		variant = neon + "-xhigh"
		flash   = "gemini-3.8-flash-tiered"
		claude  = "claude-opus-5-5"
		backup  = "gpt-6.3-astra"
	)
	r := newModelRouteTest(t, neon, backup)
	for _, model := range []string{variant, flash, claude, "neon-alias"} {
		route := r.cfg.ModelRouting.Routes[0]
		route.Model = model
		r.cfg.ModelRouting.Routes = append(r.cfg.ModelRouting.Routes, route)
	}
	r.manager.SetConfig(r.cfg)
	r.manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"antigravity": {{Name: neon, Alias: "neon-alias"}}})
	a := &Auth{ID: "catalog-a", Provider: "antigravity", Status: StatusActive}
	r.add(a, neon, variant, flash, claude, "neon-alias")
	r.login("b", "codex", backup)
	models := map[string]string{
		variant: "MODEL_PLACEHOLDER_M535", neon + "-low": "MODEL_PLACEHOLDER_M534",
		flash: "MODEL_PLACEHOLDER_M323",
	}
	groups := map[string]map[string]int{neon: {"low": 65536, "xhigh": 65536}}
	if !r.manager.StoreAntigravityModelCatalog(t.Context(), a, models, groups, nil) {
		t.Fatal("could not publish model variants")
	}
	t.Cleanup(func() { evictLocalAntigravityModelEnums(a) })
	quota := map[string]AntigravityModelQuota{
		variant:       {RemainingFraction: .05},
		neon + "-low": {RemainingFraction: .12},
		flash:         {RemainingFraction: .12},
		claude:        {RemainingFraction: .12},
	}
	expect := func(model, call string) {
		t.Helper()
		r.execute(model, "antigravity")
		r.wantCalls(call)
	}
	expect(neon, "catalog-a@"+neon)
	r.manager.SetAntigravityModelQuota(a.ID, time.Now(), quota)
	expect(neon, "b@"+backup)
	expect("neon-alias", "b@"+backup)
	expect(neon+"(low)", "catalog-a@"+neon+"(low)")
	expect(flash, "catalog-a@"+flash)
	expect(claude, "catalog-a@"+claude)

	// The bare family and literal ID share hysteresis, other models do not.
	quota[variant] = AntigravityModelQuota{RemainingFraction: .12}
	r.manager.SetAntigravityModelQuota(a.ID, time.Now(), quota)
	expect(variant, "b@"+backup)
	expect(neon, "b@"+backup)
	quota[variant] = AntigravityModelQuota{RemainingFraction: .20}
	quota[flash] = AntigravityModelQuota{RemainingFraction: .05}
	r.manager.SetAntigravityModelQuota(a.ID, time.Now(), quota)
	expect(neon, "catalog-a@"+neon)
	expect(flash, "b@"+backup)
	r.cfg.ModelRouting.Enabled = false
	r.manager.SetConfig(r.cfg)
	expect(flash, "catalog-a@"+flash)
}

func TestModelRoutingAntigravityUnknownAndReset(t *testing.T) {
	const model = "gemini-3.8-flash-tiered"
	now := time.Now()
	low := AntigravityModelQuota{RemainingFraction: .05}
	for _, tc := range []struct {
		name  string
		at    time.Time
		id    string
		quota AntigravityModelQuota
	}{
		{"reset passed", now, model, AntigravityModelQuota{ResetAt: now.Add(-time.Minute)}},
		{"stale", now.Add(-2*registry.ModelsRefreshInterval - time.Minute), model, low},
		{"absent", now, "other", low},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, model, "backup")
			r.login("a", "antigravity", model)
			r.login("b", "partner", "backup")
			r.manager.SetAntigravityModelQuota("a", now, map[string]AntigravityModelQuota{model: low})
			r.execute(model, "antigravity")
			r.wantCalls("b@backup")
			r.manager.SetAntigravityModelQuota("a", tc.at, map[string]AntigravityModelQuota{tc.id: tc.quota})
			r.execute(model, "antigravity")
			r.wantCalls("a@" + model)
			r.manager.SetAntigravityModelQuota("a", now, map[string]AntigravityModelQuota{model: {RemainingFraction: .12}})
			r.execute(model, "antigravity")
			r.wantCalls("a@" + model)
		})
	}
}

func TestModelRoutingAntigravityOtherLoginAndRelaxedPass(t *testing.T) {
	const model = "gemini-3.8-flash-tiered"
	r := newModelRouteTest(t, model, "backup")
	r.add(&Auth{ID: "a", Provider: "antigravity", Attributes: map[string]string{"priority": "100"}}, model)
	r.login("b", "antigravity", model)
	r.add(&Auth{ID: "c", Provider: "codex", Quota: observedModelQuota("codex", time.Now(), map[string]string{"x-codex-primary-used-percent": "98"})}, "backup")
	low := map[string]AntigravityModelQuota{model: {RemainingFraction: .05}}
	r.manager.SetAntigravityModelQuota("a", time.Now(), low)
	r.execute(model, "antigravity")
	r.wantCalls("b@" + model)
	r.manager.SetAntigravityModelQuota("b", time.Now(), low)
	r.execute(model, "antigravity")
	r.wantCalls("a@" + model)
}

func TestModelRoutingAntigravityWindowBoundaries(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := antigravityQuotaSnapshot{observedAt: now, models: map[string]AntigravityModelQuota{
		"neon":  {RemainingFraction: .05},
		"flash": {ResetAt: now.Add(time.Minute)},
	}}
	if window, ok := s.window("neon", now.Add(2*registry.ModelsRefreshInterval)); !ok || window.remaining != 5 {
		t.Fatalf("at maximum age got %v, %v, want 5, true", window.remaining, ok)
	}
	if _, ok := s.window("neon", now.Add(2*registry.ModelsRefreshInterval+time.Nanosecond)); ok {
		t.Fatal("stale quota still known")
	}
	if window, ok := s.window("flash", now); !ok || window.remaining != 0 {
		t.Fatalf("reset-only window got %v, %v, want 0, true", window.remaining, ok)
	}
	if _, ok := s.window("flash", now.Add(time.Minute)); ok {
		t.Fatal("window still active at reset time")
	}
}
