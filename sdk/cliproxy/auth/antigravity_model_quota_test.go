package auth

import (
	"testing"
	"time"
)

func TestAntigravityModelQuotaLifetime(t *testing.T) {
	m := NewManager(nil, nil, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "antigravity", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1800000000, 0)
	models := map[string]AntigravityModelQuota{"neon": {RemainingFraction: 0.05}}
	m.SetAntigravityModelQuota(a.ID, at, models)
	delete(models, "neon")
	snapshot := m.modelRouteQuota.antigravity[a.ID]
	if quota, ok := snapshot.models["neon"]; !ok || quota.RemainingFraction != 0.05 || !snapshot.observedAt.Equal(at) {
		t.Fatalf("quota snapshot did not retain the original observation: %+v", snapshot)
	}
	models["flash"] = AntigravityModelQuota{RemainingFraction: 0.1}
	m.SetAntigravityModelQuota(a.ID, at.Add(time.Hour), models)
	if _, ok := m.modelRouteQuota.antigravity[a.ID].models["neon"]; ok {
		t.Fatal("new catalog retained quota for a missing model")
	}
	checkForgotten := func() {
		t.Helper()
		if _, ok := m.modelRouteQuota.antigravity[a.ID]; ok {
			t.Fatal("credential retained a quota snapshot")
		}
	}
	m.SetAntigravityModelQuota(a.ID, at.Add(2*time.Hour), nil)
	checkForgotten()
	m.SetAntigravityModelQuota(a.ID, at, models)
	a.Disabled = true
	if _, errUpdate := m.Update(t.Context(), a); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	checkForgotten()
	a.Disabled = false
	if _, errUpdate := m.Update(t.Context(), a); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	m.SetAntigravityModelQuota(a.ID, at, models)
	m.Remove(t.Context(), a.ID)
	checkForgotten()
}
