package auth

import (
	"maps"
	"reflect"
	"testing"
	"time"
)

func TestParseAntigravityModelQuota(t *testing.T) {
	hints, ok := ParseAntigravityModelCapabilityHints([]byte(`{"models":{
		" GEMINI-4-Neon-XHIGH ":{"quotaInfo":{"remainingFraction":0.05,"resetTime":"2027-01-02T03:04:05.123Z"}},
		"gemini-3.8-flash-tiered":{"quotaInfo":{"remainingFraction":1}},
		"exhausted":{"quotaInfo":{"resetTime":"2027-01-02T03:04:05.123Z"}},
		"zero":{"quotaInfo":{"remainingFraction":0}},
		"none":{},"empty":{"quotaInfo":{}},"wrong-type":{"quotaInfo":true},
		"nan":{"quotaInfo":{"remainingFraction":"NaN","resetTime":"2027-01-02T03:04:05Z"}},
		"null":{"quotaInfo":{"remainingFraction":null,"resetTime":"2027-01-02T03:04:05Z"}},
		"invalid":{"quotaInfo":{"remainingFraction":false}},
		"negative":{"quotaInfo":{"remainingFraction":-0.01}},
		"overshoot":{"quotaInfo":{"remainingFraction":1.01}},
		"bad-reset":{"quotaInfo":{"remainingFraction":0.01,"resetTime":"today"}},
		"disabled":{"disabled":true,"quotaInfo":{"remainingFraction":0.05}},
		"unavailable":{"available":false,"quotaInfo":{"remainingFraction":0.05}}
	}}`))
	if !ok {
		t.Fatal("invalid quota discarded the catalog")
	}
	at := time.Date(2027, 1, 2, 3, 4, 5, 123000000, time.UTC)
	want := map[string]AntigravityModelQuota{
		"gemini-4-neon-xhigh":     {RemainingFraction: 0.05, ResetAt: at},
		"gemini-3.8-flash-tiered": {RemainingFraction: 1},
		"exhausted":               {ResetAt: at},
		"zero":                    {},
	}
	if !maps.Equal(hints.ModelQuota, want) {
		t.Fatalf("model quota = %+v, want %+v", hints.ModelQuota, want)
	}
	clone := hints.Clone()
	delete(hints.ModelQuota, "exhausted")
	if !maps.Equal(clone.ModelQuota, want) {
		t.Fatal("cloned hints lost or shared per-model quota")
	}
	persisted := BuildPersistedAntigravityCapabilityHints("project", "", clone)
	clone.ModelQuota = nil
	if persisted == nil || !reflect.DeepEqual(persisted, BuildPersistedAntigravityCapabilityHints("project", "", clone)) {
		t.Fatal("quota changed the persisted catalog")
	}
	restored, ok := ParsePersistedAntigravityCapabilityHints(map[string]any{AntigravityPersistedHintsMetaKey: persisted}, "project", "")
	if !ok || restored.ModelQuota != nil {
		t.Fatal("persisted hints must restore capabilities without quota")
	}
}
