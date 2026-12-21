package auth

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func observedModelQuota(provider string, now time.Time, signals map[string]string) QuotaState {
	headers := make(http.Header, len(signals))
	for key, value := range signals {
		headers.Set(key, value)
	}
	var quota QuotaState
	quota.ObserveResponseHeadersForProvider(provider, headers, now)
	return quota
}

func TestModelRoutingRemainingPercent(t *testing.T) {
	now := time.Unix(1800000000, 0)
	reset := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	for _, tc := range []struct {
		name, provider string
		signals        map[string]string
		want           float64
		known          bool
	}{
		{"most used Codex window", "codex", map[string]string{
			"x-codex-primary-used-percent": "92.5", "x-codex-secondary-used-percent": "76",
			"x-codex-additional-review-primary-used-percent": "100",
		}, 7.5, true},
		{"Codex absolute reset", "codex", map[string]string{
			"x-codex-primary-used-percent": "99", "x-codex-primary-reset-at": reset(0),
			"x-codex-secondary-used-percent": "52", "x-codex-secondary-reset-at": reset(time.Second),
		}, 48, true},
		{"Codex relative reset", "codex", map[string]string{
			"x-codex-secondary-used-percent": "98", "x-codex-secondary-reset-after-seconds": "60",
		}, 0, false},
		{"Codex before reset", "codex", map[string]string{
			"x-codex-secondary-used-percent": "95", "x-codex-secondary-reset-after-seconds": "61",
		}, 5, true},
		{"Codex reached active", "codex", map[string]string{
			"x-codex-limit-reached": "true", "x-codex-primary-used-percent": "78",
		}, 0, true},
		{"Codex reached reset only", "codex", map[string]string{
			"x-codex-limit-reached": "true", "x-codex-primary-reset-at": reset(time.Minute),
		}, 0, true},
		{"Codex reached expired", "codex", map[string]string{
			"x-codex-limit-reached": "true", "x-codex-primary-used-percent": "100",
			"x-codex-primary-reset-at": reset(-time.Second),
		}, 0, false},
		{"Codex additional only", "codex", map[string]string{
			"x-codex-limit-reached": "true", "x-codex-additional-foo-primary-used-percent": "95",
		}, 0, false},
		{"Codex overshoot", "codex", map[string]string{"x-codex-primary-used-percent": "104"}, 0, true},
		{"Claude overshoot", "claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "1.03"}, 0, true},
		{"most used Claude window", "claude", map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "0.5", "anthropic-ratelimit-unified-7d-utilization": "0.94",
		}, 6, true},
		{"Claude after weekly reset", "claude", map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "0", "anthropic-ratelimit-unified-7d-utilization": "1",
			"anthropic-ratelimit-unified-7d-reset": reset(0),
		}, 100, true},
		{"Claude expired", "claude", map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "1", "anthropic-ratelimit-unified-5h-reset": reset(-time.Minute),
		}, 0, false},
		{"invalid Claude", "claude", map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "NaN", "anthropic-ratelimit-unified-7d-utilization": "inf",
		}, 0, false},
		{"invalid Codex", "codex", map[string]string{
			"x-codex-primary-used-percent": "-1", "x-codex-secondary-used-percent": "invalid",
		}, 0, false},
		{"no snapshot", "codex", nil, 0, false},
		{"unsupported provider", "gemini", map[string]string{"x-codex-primary-used-percent": "99"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quota := observedModelQuota(tc.provider, now.Add(-time.Minute), tc.signals)
			got, known := headerRemainingPercent(tc.provider, quota, now)
			if known != tc.known || got != tc.want {
				t.Fatalf("remainingPercent = %v, %v; want %v, %v", got, known, tc.want, tc.known)
			}
		})
	}
}

func TestModelRoutingQuotaHysteresis(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var tracker modelRouteQuota
			a := &Auth{ID: "a", Provider: provider}
			b := &Auth{ID: "b", Provider: provider}
			observe := func(auth *Auth, used float64, wantLow bool) {
				t.Helper()
				now = now.Add(time.Second)
				signals := make(map[string]string)
				if used >= 0 {
					if provider == "codex" {
						signals["x-codex-primary-used-percent"] = strconv.FormatFloat(used, 'f', -1, 64)
						signals["x-codex-primary-reset-after-seconds"] = "60"
					} else {
						signals["anthropic-ratelimit-unified-5h-utilization"] = strconv.FormatFloat(used/100, 'f', -1, 64)
						signals["anthropic-ratelimit-unified-5h-reset"] = strconv.FormatInt(now.Add(time.Minute).Unix(), 10)
					}
				}
				auth.Quota = observedModelQuota(provider, now, signals)
				if got := tracker.isLow(auth, "", now, 10, 15); got != wantLow {
					t.Fatalf("credential %s used %v%%: low = %v, want %v", auth.ID, used, got, wantLow)
				}
			}
			observe(a, 90, true)
			observe(b, 88, false)
			observe(a, 88, true)
			observe(a, 85, true)
			observe(a, 80, false)
			observe(a, 92, true)
			observe(a, -1, false)
			observe(a, 88, false)
			observe(a, 98, true)
			if tracker.isLow(a, "", now.Add(time.Minute), 10, 15) {
				t.Fatal("expired window left credential low")
			}
		})
	}
}
