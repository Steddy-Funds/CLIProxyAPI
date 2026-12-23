package auth

import (
	"net/http"
	"strconv"
	"sync"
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
		{"Claude refused below its limit", "claude", map[string]string{
			"anthropic-ratelimit-unified-7d-utilization": "0.6", "anthropic-ratelimit-unified-7d-status": "rejected",
		}, 0, true},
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
			// The fullest window, as the credential is judged by.
			got, known := 100.0, false
			for _, window := range headerQuotaWindows(tc.provider, quota, now) {
				got, known = min(got, window.remaining), true
			}
			if !known {
				got = 0
			}
			if known != tc.known || got != tc.want {
				t.Fatalf("remainingPercent = %v, %v; want %v, %v", got, known, tc.want, tc.known)
			}
		})
	}
}

func TestModelRoutingQuotaHysteresis(t *testing.T) {
	reserve := quotaReserve{low: 10, recoverAbove: 15}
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
				if got := tracker.isLow(auth, "", now, reserve); got != wantLow {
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
			if tracker.isLow(a, "", now.Add(time.Minute), reserve) {
				t.Fatal("expired window left credential low")
			}
		})
	}
}

// The clock is mocked: every reset is given from now, and now only moves by hand.
func TestModelRoutingReserveLiftedBeforeReset(t *testing.T) {
	now := time.Unix(1800000000, 0)
	const week, fiveHours = "anthropic-ratelimit-unified-7d-", "anthropic-ratelimit-unified-5h-"
	at := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	reserve := quotaReserve{low: 3, recoverAbove: 5, resetSoon: 12 * time.Hour}
	off := quotaReserve{low: 3, recoverAbove: 5}
	for _, tc := range []struct {
		name, provider string
		reserve        quotaReserve
		signals        map[string]string
		wantLow        bool
	}{
		{"week resets in days", "claude", reserve, map[string]string{week + "utilization": "0.97", week + "reset": at(48 * time.Hour)}, true},
		{"week at the old mark", "claude", reserve, map[string]string{week + "utilization": "0.9", week + "reset": at(48 * time.Hour)}, false},
		{"week resets just outside", "claude", reserve, map[string]string{week + "utilization": "0.99", week + "reset": at(12*time.Hour + time.Second)}, true},
		{"week resets within", "claude", reserve, map[string]string{week + "utilization": "0.99", week + "reset": at(12 * time.Hour)}, false},
		{"setting off", "claude", off, map[string]string{week + "utilization": "0.99", week + "reset": at(time.Hour)}, true},
		{"unknown reset", "claude", reserve, map[string]string{week + "utilization": "0.99"}, true},
		{"unreadable reset", "claude", reserve, map[string]string{week + "utilization": "0.99", week + "reset": "soon"}, true},
		{"nothing left", "claude", reserve, map[string]string{week + "utilization": "1", week + "reset": at(time.Hour)}, true},
		{"refused with some left", "claude", reserve, map[string]string{week + "utilization": "0.99", week + "reset": at(time.Hour), week + "status": "rejected"}, true},
		{"five hours never lift the week", "claude", reserve, map[string]string{
			fiveHours + "utilization": "0.99", fiveHours + "reset": at(time.Hour),
			week + "utilization": "0.98", week + "reset": at(72 * time.Hour),
		}, true},
		{"five hours nearly used, week open", "claude", reserve, map[string]string{
			fiveHours + "utilization": "0.99", fiveHours + "reset": at(time.Hour),
			week + "utilization": "0.4", week + "reset": at(72 * time.Hour),
		}, false},
		{"week lifted, five hours refused", "claude", reserve, map[string]string{
			fiveHours + "utilization": "1", fiveHours + "reset": at(time.Hour), fiveHours + "status": "rejected",
			week + "utilization": "0.98", week + "reset": at(6 * time.Hour),
		}, true},
		{"Codex delay from observation", "codex", reserve, map[string]string{
			"x-codex-secondary-used-percent": "99", "x-codex-secondary-reset-after-seconds": "43200",
		}, false},
		{"Codex reset in days", "codex", reserve, map[string]string{
			"x-codex-secondary-used-percent": "99", "x-codex-secondary-reset-after-seconds": "172800",
		}, true},
		{"Codex limit reached", "codex", reserve, map[string]string{
			"x-codex-limit-reached": "true", "x-codex-secondary-used-percent": "99", "x-codex-secondary-reset-at": at(time.Hour),
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracker modelRouteQuota
			auth := &Auth{ID: "a", Provider: tc.provider, Quota: observedModelQuota(tc.provider, now, tc.signals)}
			if got := tracker.isLow(auth, "", now, tc.reserve); got != tc.wantLow {
				t.Fatalf("low = %v, want %v", got, tc.wantLow)
			}
		})
	}
}

// Each window keeps its own state between the marks, also while the clock runs into the lift.
func TestModelRoutingReserveIsPerWindow(t *testing.T) {
	start := time.Unix(1800000000, 0)
	reserve := quotaReserve{low: 3, recoverAbove: 5, resetSoon: 12 * time.Hour}
	weekReset := start.Add(20 * time.Hour)
	var tracker modelRouteQuota
	auth := &Auth{ID: "a", Provider: "claude"}
	for _, step := range []struct {
		name        string
		after       time.Duration
		five, week  string
		fiveReset   time.Duration
		wantSetBack bool
	}{
		{"week reaches the mark", 0, "0.1", "0.97", 4 * time.Hour, true},
		{"week between the marks stays aside", time.Minute, "0.1", "0.96", 4 * time.Hour, true},
		{"a full five hours changes nothing", 2 * time.Minute, "0.99", "0.96", 4 * time.Hour, true},
		{"the week's reset comes near", 8 * time.Hour, "0.1", "0.98", 4 * time.Hour, false},
		{"used to the last percent", 19 * time.Hour, "0.1", "0.995", 4 * time.Hour, false},
		{"nothing left", 19*time.Hour + time.Minute, "0.1", "1", 4 * time.Hour, true},
	} {
		now := start.Add(step.after)
		auth.Quota = observedModelQuota("claude", now, map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": step.five,
			"anthropic-ratelimit-unified-5h-reset":       strconv.FormatInt(now.Add(step.fiveReset).Unix(), 10),
			"anthropic-ratelimit-unified-7d-utilization": step.week,
			"anthropic-ratelimit-unified-7d-reset":       strconv.FormatInt(weekReset.Unix(), 10),
		})
		if got := tracker.isLow(auth, "", now, reserve); got != step.wantSetBack {
			t.Fatalf("%s: low = %v, want %v", step.name, got, step.wantSetBack)
		}
	}
	if tracker.isLow(auth, "", weekReset, reserve) {
		t.Fatal("the week's reset left the credential low")
	}
}

func TestModelRoutingReserveLiftedForAntigravityModel(t *testing.T) {
	now := time.Unix(1800000000, 0)
	reserve := quotaReserve{low: 3, recoverAbove: 5, resetSoon: 12 * time.Hour}
	m := NewManager(nil, nil, nil)
	m.SetAntigravityModelQuota("a", now, map[string]AntigravityModelQuota{
		"soon":    {RemainingFraction: 0.01, ResetAt: now.Add(2 * time.Hour)},
		"days":    {RemainingFraction: 0.01, ResetAt: now.Add(48 * time.Hour)},
		"unknown": {RemainingFraction: 0.01},
		"empty":   {ResetAt: now.Add(2 * time.Hour)},
	})
	auth := &Auth{ID: "a", Provider: "antigravity"}
	for range 2 { // the second round reads the state the first one left
		for model, want := range map[string]bool{"soon": false, "days": true, "unknown": true, "empty": true} {
			if got := m.modelRouteQuota.isLow(auth, model, now, reserve); got != want {
				t.Fatalf("%s: low = %v, want %v", model, got, want)
			}
		}
	}
}

func TestModelRoutingWindowLeavesNoStateForAnother(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var tracker modelRouteQuota
	auth := &Auth{ID: "a", Provider: "claude"}
	for _, step := range []struct {
		five, week string
		want       bool
	}{{"0.98", "0.96", true}, {"0.1", "0.96", false}} {
		auth.Quota = observedModelQuota("claude", now, map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": step.five, "anthropic-ratelimit-unified-7d-utilization": step.week,
		})
		if got := tracker.isLow(auth, "", now, quotaReserve{low: 3, recoverAbove: 5}); got != step.want {
			t.Fatalf("five hours %s, week %s: low = %v, want %v", step.five, step.week, got, step.want)
		}
	}
}

// x-codex-limit-reached covers the login, not a window: it is the fullest one that was refused.
func TestModelRoutingCodexLimitReachedIsOfTheFullestWindow(t *testing.T) {
	observed := time.Unix(1800000000, 0)
	reserve := quotaReserve{low: 3, recoverAbove: 5, resetSoon: 12 * time.Hour}
	signals := func(more map[string]string) map[string]string {
		all := map[string]string{
			"x-codex-limit-reached":        "true",
			"x-codex-primary-used-percent": "100", "x-codex-primary-window-minutes": "300", "x-codex-primary-reset-after-seconds": "7200",
		}
		for name, value := range more {
			all[name] = value
		}
		return all
	}
	week := signals(map[string]string{
		"x-codex-secondary-used-percent": "40", "x-codex-secondary-window-minutes": "10080", "x-codex-secondary-reset-after-seconds": "432000",
	})
	empty := signals(map[string]string{"x-codex-secondary-used-percent": "0", "x-codex-secondary-window-minutes": "0"})
	for _, tc := range []struct {
		name    string
		signals map[string]string
		after   time.Duration
		want    bool
	}{
		{"refused on five hours", week, time.Hour, true},
		{"five hours reset, week open", week, 3 * time.Hour, false},
		{"four days on", week, 99 * time.Hour, false},
		{"empty slot, refused", empty, time.Hour, true},
		{"empty slot, long after", empty, 1000 * time.Hour, false},
		{"fullest below its limit", signals(map[string]string{
			"x-codex-primary-used-percent": "78", "x-codex-secondary-used-percent": "40", "x-codex-secondary-window-minutes": "10080",
		}), time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracker modelRouteQuota
			auth := &Auth{ID: "a", Provider: "codex", Quota: observedModelQuota("codex", observed, tc.signals)}
			if got := tracker.isLow(auth, "", observed.Add(tc.after), reserve); got != tc.want {
				t.Fatalf("low = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestModelRoutingCodexWeekKeepsItsStateInAnotherSlot(t *testing.T) {
	now := time.Unix(1800000000, 0)
	reserve := quotaReserve{low: 3, recoverAbove: 5}
	var tracker modelRouteQuota
	auth := &Auth{ID: "a", Provider: "codex"}
	for _, step := range []struct{ slot, used string }{{"secondary", "97"}, {"primary", "96"}} {
		auth.Quota = observedModelQuota("codex", now, map[string]string{
			"x-codex-" + step.slot + "-used-percent": step.used, "x-codex-" + step.slot + "-window-minutes": "10080",
		})
		if !tracker.isLow(auth, "", now, reserve) {
			t.Fatalf("week at %s%% in the %s slot is not low", step.used, step.slot)
		}
	}
}

func TestModelRoutingFreeResetLiftsTheReserve(t *testing.T) {
	now := time.Unix(1800000000, 0)
	reserve := quotaReserve{low: 10, recoverAbove: 15, resetSoon: 5 * time.Hour}
	for _, provider := range []struct{ name, used, reset string }{
		{"claude", "anthropic-ratelimit-unified-7d-utilization", "anthropic-ratelimit-unified-7d-reset"},
		{"codex", "x-codex-secondary-used-percent", "x-codex-secondary-reset-at"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			for _, step := range []struct {
				name       string
				resets     map[string]FreeReset
				used       float64
				a, bystand bool
			}{
				{"nothing known", nil, 90, true, true},
				{"a has one", map[string]FreeReset{"a": {ReadAt: now}}, 90, false, true},
				{"the last percent", map[string]FreeReset{"a": {ReadAt: now}}, 99.5, false, true},
				{"nothing left", map[string]FreeReset{"a": {ReadAt: now}}, 100, true, true},
				{"back above nothing", map[string]FreeReset{"a": {ReadAt: now}}, 99, false, true},
				{"redeemed or unknown", map[string]FreeReset{}, 99, true, true},
				{"held until above 15", nil, 85, true, true},
				{"back above 15", nil, 84, false, false},
				{"open between the marks", nil, 89, false, false},
			} {
				m.SetFreeResets(step.resets)
				used := step.used
				if provider.name == "claude" {
					used /= 100
				}
				quota := observedModelQuota(provider.name, now, map[string]string{
					provider.used:  strconv.FormatFloat(used, 'f', -1, 64),
					provider.reset: strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10),
				})
				for id, want := range map[string]bool{"a": step.a, "b": step.bystand} {
					if got := m.modelRouteQuota.isLow(&Auth{ID: id, Provider: provider.name, Quota: quota}, "", now, reserve); got != want {
						t.Fatalf("%s: login %s low = %v, want %v", step.name, id, got, want)
					}
				}
			}
		})
	}
}

func TestModelRoutingFreeResetMustBeFreshAndUnexpired(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name    string
		reset   FreeReset
		wantLow bool
	}{
		{"just read, never expires", FreeReset{ReadAt: now}, false},
		{"as old as counts", FreeReset{ReadAt: now.Add(-maxFreeResetAge)}, false},
		{"too old", FreeReset{ReadAt: now.Add(-maxFreeResetAge - time.Second)}, true},
		{"read in a future the clock left", FreeReset{ReadAt: now.Add(48 * time.Hour)}, true},
		{"expires later", FreeReset{ReadAt: now, Until: now.Add(time.Second)}, false},
		{"expired since", FreeReset{ReadAt: now.Add(-time.Minute), Until: now}, true},
		{"zero", FreeReset{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetFreeResets(map[string]FreeReset{"a": tc.reset})
			auth := &Auth{ID: "a", Provider: "claude", Quota: observedModelQuota("claude", now, map[string]string{
				"anthropic-ratelimit-unified-7d-utilization": "0.95",
			})}
			if got := m.modelRouteQuota.isLow(auth, "", now, quotaReserve{low: 10, recoverAbove: 15}); got != tc.wantLow {
				t.Fatalf("low = %v, want %v", got, tc.wantLow)
			}
		})
	}
}

func TestModelRoutingRemovedLoginLeavesNoFreeReset(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, nil, nil)
	given := map[string]FreeReset{"a": {ReadAt: now}, "b": {ReadAt: now}}
	m.SetFreeResets(given)
	m.modelRouteQuota.forget("a")
	if m.modelRouteQuota.freeResets["a"].usable(now) || !m.modelRouteQuota.freeResets["b"].usable(now) || len(given) != 2 {
		t.Fatalf("known = %v, given = %v", m.modelRouteQuota.freeResets, given)
	}
}

// The poller publishes while requests are judged. Run with -race.
func TestModelRoutingFreeResetsWhileJudging(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, nil, nil)
	auth := &Auth{ID: "a", Provider: "claude", Quota: observedModelQuota("claude", now, map[string]string{
		"anthropic-ratelimit-unified-7d-utilization": "0.95",
	})}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 500 {
				m.modelRouteQuota.isLow(auth, "", now, quotaReserve{low: 10, recoverAbove: 15})
			}
		})
	}
	resets := map[string]FreeReset{"a": {ReadAt: now}}
	for range 500 {
		m.SetFreeResets(resets)
		m.modelRouteQuota.forget("a")
		m.SetFreeResets(nil)
	}
	wg.Wait()
}
