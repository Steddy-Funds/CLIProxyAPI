package auth

import (
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// headerRemainingPercent reads only credential-wide windows. Additional Codex limits
// and Claude model-specific windows need not apply to the requested model.
func headerRemainingPercent(provider string, quota QuotaState, now time.Time) (float64, bool) {
	if len(quota.Signals) == 0 {
		return 0, false
	}
	signal := func(name string) string {
		if value, ok := quota.Signals[http.CanonicalHeaderKey(name)]; ok {
			return strings.TrimSpace(value)
		}
		return strings.TrimSpace(quota.Signals[name])
	}

	var windows [2]string
	var usageField, resetField string
	var scale float64
	var limitReached bool
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		windows = [2]string{"x-codex-primary-", "x-codex-secondary-"}
		usageField, resetField, scale = "used-percent", "reset-at", 1
		limitReached = strings.EqualFold(signal("x-codex-limit-reached"), "true")
	case "claude":
		windows = [2]string{"anthropic-ratelimit-unified-5h-", "anthropic-ratelimit-unified-7d-"}
		usageField, resetField, scale = "utilization", "reset", 100
	default:
		return 0, false
	}

	maxUsed := -1.0
	for _, window := range windows {
		reset, errReset := strconv.ParseInt(signal(window+resetField), 10, 64)
		if errReset == nil && reset <= now.Unix() {
			continue
		}
		hasReset := errReset == nil
		if usageField == "used-percent" && !quota.ObservedAt.IsZero() {
			if seconds, errSeconds := strconv.ParseInt(signal(window+"reset-after-seconds"), 10, 64); errSeconds == nil {
				if seconds <= int64(now.Sub(quota.ObservedAt)/time.Second) {
					continue
				}
				hasReset = true
			}
		}
		used, errUsed := strconv.ParseFloat(signal(window+usageField), 64)
		valid := errUsed == nil && used >= 0 && !math.IsInf(used, 0)
		if limitReached && (valid || hasReset) {
			return 0, true
		}
		if valid {
			// Providers can report a small overshoot after the last request.
			maxUsed = max(maxUsed, min(100, used*scale))
		}
	}
	if maxUsed < 0 {
		return 0, false
	}
	return 100 - maxUsed, true
}

// AntigravityModelQuota describes one model's window in fetchAvailableModels.
type AntigravityModelQuota struct {
	RemainingFraction float64
	ResetAt           time.Time
}

type antigravityQuotaSnapshot struct {
	observedAt time.Time
	models     map[string]AntigravityModelQuota
}

type modelRouteQuota struct {
	mu          sync.Mutex
	low         map[string]map[string]bool // credential ID -> catalog ID (empty for credential-wide limits)
	antigravity map[string]antigravityQuotaSnapshot
}

// SetAntigravityModelQuota replaces the credential's in-memory quota at catalog
// publication. Keys are normalized upstream model IDs. An empty catalog clears it.
func (m *Manager) SetAntigravityModelQuota(authID string, observedAt time.Time, quota map[string]AntigravityModelQuota) {
	if m == nil || authID == "" {
		return
	}
	q := &m.modelRouteQuota
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(quota) == 0 || observedAt.IsZero() {
		delete(q.antigravity, authID)
		delete(q.low, authID)
		return
	}
	// Discard low state if the previous window ended between requests or
	// the model disappeared from the replacement catalog.
	previous := q.antigravity[authID]
	for model := range q.low[authID] {
		_, stillActive := previous.remainingPercent(model, observedAt)
		if _, present := quota[model]; !present || !stillActive {
			delete(q.low[authID], model)
		}
	}
	if q.antigravity == nil {
		q.antigravity = make(map[string]antigravityQuotaSnapshot)
	}
	q.antigravity[authID] = antigravityQuotaSnapshot{observedAt: observedAt, models: maps.Clone(quota)}
}

func (s antigravityQuotaSnapshot) remainingPercent(model string, now time.Time) (float64, bool) {
	quota, ok := s.models[model]
	if !ok || s.observedAt.IsZero() || now.Sub(s.observedAt) > 2*registry.ModelsRefreshInterval ||
		(!quota.ResetAt.IsZero() && !quota.ResetAt.After(now)) {
		return 0, false
	}
	if fraction := quota.RemainingFraction; fraction >= 0 && fraction <= 1 {
		return 100 * fraction, true
	}
	return 0, false
}

func (q *modelRouteQuota) isLow(auth *Auth, scope string, now time.Time, low, recoverAbove float64) bool {
	remaining, known := headerRemainingPercent(auth.Provider, auth.Quota, now)
	q.mu.Lock()
	defer q.mu.Unlock()
	if scope != "" {
		remaining, known = q.antigravity[auth.ID].remainingPercent(scope, now)
	}
	scopes := q.low[auth.ID]
	switch {
	case !known || remaining > recoverAbove:
		delete(scopes, scope)
		if len(scopes) == 0 {
			delete(q.low, auth.ID)
		}
	case remaining <= low:
		if q.low == nil {
			q.low = make(map[string]map[string]bool)
		}
		if scopes == nil {
			scopes = make(map[string]bool)
			q.low[auth.ID] = scopes
		}
		scopes[scope] = true
	}
	return scopes[scope]
}

func (q *modelRouteQuota) forget(id string) {
	q.mu.Lock()
	delete(q.low, id)
	delete(q.antigravity, id)
	q.mu.Unlock()
}
