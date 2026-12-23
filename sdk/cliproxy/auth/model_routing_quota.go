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

// quotaReserve is the share of a window kept back, in percent remaining.
type quotaReserve struct {
	low, recoverAbove float64
	// resetSoon lifts the reserve of a window that resets within it: what is left
	// there would be lost.
	resetSoon time.Duration
}

// quotaWindow is one active usage window of a credential.
type quotaWindow struct {
	key       string // names the window among the credential's others
	remaining float64
	resetAt   time.Time // zero when the provider did not say
}

// reserveLifted reports whether the window may be used up. A window without anything
// left is exhausted or refused, so its reset time does not matter.
func (w quotaWindow) reserveLifted(now time.Time, soon time.Duration) bool {
	return w.remaining > 0 && w.resetAt.After(now) && !w.resetAt.After(now.Add(soon))
}

// headerQuotaWindows reads only credential-wide windows. Additional Codex limits
// and Claude model-specific windows need not apply to the requested model.
func headerQuotaWindows(provider string, quota QuotaState, now time.Time) []quotaWindow {
	if len(quota.Signals) == 0 {
		return nil
	}
	signal := func(name string) string {
		if value, ok := quota.Signals[http.CanonicalHeaderKey(name)]; ok {
			return strings.TrimSpace(value)
		}
		return strings.TrimSpace(quota.Signals[name])
	}

	var prefixes [2]string
	var usageField, resetField string
	var scale float64
	var limitReached bool
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		prefixes = [2]string{"x-codex-primary-", "x-codex-secondary-"}
		usageField, resetField, scale = "used-percent", "reset-at", 1
		limitReached = strings.EqualFold(signal("x-codex-limit-reached"), "true")
	case "claude":
		prefixes = [2]string{"anthropic-ratelimit-unified-5h-", "anthropic-ratelimit-unified-7d-"}
		usageField, resetField, scale = "utilization", "reset", 100
	default:
		return nil
	}

	var used [2]float64
	fullest := -1
	for i, prefix := range prefixes {
		value, errUsed := strconv.ParseFloat(signal(prefix+usageField), 64)
		used[i] = -1 // not read
		if errUsed == nil && value >= 0 && !math.IsInf(value, 0) {
			used[i] = value
		}
		reported := used[i] >= 0 || signal(prefix+resetField) != "" || signal(prefix+"reset-after-seconds") != ""
		if reported && (fullest < 0 || used[i] > used[fullest]) {
			fullest = i
		}
	}

	var windows []quotaWindow
	for i, prefix := range prefixes {
		window := quotaWindow{key: prefix}
		// A Codex week can move to the other slot, so its length names it.
		if minutes := signal(prefix + "window-minutes"); minutes != "" {
			window.key = minutes
		}
		if reset, errReset := strconv.ParseInt(signal(prefix+resetField), 10, 64); errReset == nil {
			if reset <= now.Unix() {
				continue
			}
			window.resetAt = time.Unix(reset, 0)
		}
		if usageField == "used-percent" && !quota.ObservedAt.IsZero() {
			if seconds, errSeconds := strconv.ParseInt(signal(prefix+"reset-after-seconds"), 10, 64); errSeconds == nil {
				if seconds <= int64(now.Sub(quota.ObservedAt)/time.Second) {
					continue
				}
				if window.resetAt.IsZero() {
					window.resetAt = quota.ObservedAt.Add(time.Duration(seconds) * time.Second)
				}
			}
		}
		// Codex reports a refusal for the whole login. It is the fullest window's, even
		// one that has ended since. Claude sends a status per window.
		refused := limitReached && i == fullest || strings.EqualFold(signal(prefix+"status"), "rejected")
		switch {
		case refused && (used[i] >= 0 || !window.resetAt.IsZero()):
			window.remaining = 0
		case used[i] >= 0:
			// Providers can report a small overshoot after the last request.
			window.remaining = 100 - min(100, used[i]*scale)
		default:
			continue
		}
		windows = append(windows, window)
	}
	return windows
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

// maxFreeResetAge is how long a read of a free reset counts. Reads come at least
// every half hour and a failed one takes the free reset back at once, so this only
// ends what a poller that stopped or hangs left behind.
const maxFreeResetAge = time.Hour

// FreeReset says that a credential had a free usage reset left when it was read.
type FreeReset struct {
	ReadAt time.Time
	Until  time.Time // when the last of them expires, zero when one never does
}

func (f FreeReset) usable(now time.Time) bool {
	return now.Sub(f.ReadAt).Abs() <= maxFreeResetAge && (f.Until.IsZero() || f.Until.After(now))
}

type modelRouteQuota struct {
	mu          sync.Mutex
	low         map[string]map[string]bool // credential ID -> window key (the catalog ID on Antigravity)
	antigravity map[string]antigravityQuotaSnapshot
	freeResets  map[string]FreeReset
}

// SetFreeResets replaces what is known about free resets, by credential ID. A
// credential left out has none, or none that is known: it keeps the normal reserve.
func (m *Manager) SetFreeResets(resets map[string]FreeReset) {
	if m == nil {
		return
	}
	resets = maps.Clone(resets)
	q := &m.modelRouteQuota
	q.mu.Lock()
	q.freeResets = resets
	q.mu.Unlock()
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
		_, stillActive := previous.window(model, observedAt)
		if _, present := quota[model]; !present || !stillActive {
			delete(q.low[authID], model)
		}
	}
	if q.antigravity == nil {
		q.antigravity = make(map[string]antigravityQuotaSnapshot)
	}
	q.antigravity[authID] = antigravityQuotaSnapshot{observedAt: observedAt, models: maps.Clone(quota)}
}

func (s antigravityQuotaSnapshot) window(model string, now time.Time) (quotaWindow, bool) {
	quota, ok := s.models[model]
	if !ok || s.observedAt.IsZero() || now.Sub(s.observedAt) > 2*registry.ModelsRefreshInterval ||
		(!quota.ResetAt.IsZero() && !quota.ResetAt.After(now)) {
		return quotaWindow{}, false
	}
	if fraction := quota.RemainingFraction; fraction >= 0 && fraction <= 1 {
		return quotaWindow{key: model, remaining: 100 * fraction, resetAt: quota.ResetAt}, true
	}
	return quotaWindow{}, false
}

// isLow reports whether the credential is set aside. Every window keeps its own
// reserve and its own state: one that resets soon says nothing about the others. A
// free reset refills the week, so a credential that has one keeps nothing back.
func (q *modelRouteQuota) isLow(auth *Auth, scope string, now time.Time, reserve quotaReserve) bool {
	windows := headerQuotaWindows(auth.Provider, auth.Quota, now)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.freeResets[auth.ID].usable(now) {
		reserve.low, reserve.recoverAbove = 0, 0
	}
	previous := q.low[auth.ID]
	next := make(map[string]bool)
	if scope != "" {
		windows = nil
		if window, known := q.antigravity[auth.ID].window(scope, now); known {
			windows = []quotaWindow{window}
		}
		// The credential's other models keep their state.
		maps.Copy(next, previous)
		delete(next, scope)
	}
	low := false
	for _, window := range windows {
		if window.reserveLifted(now, reserve.resetSoon) || window.remaining > reserve.recoverAbove ||
			(window.remaining > reserve.low && !previous[window.key]) {
			continue
		}
		next[window.key] = true
		low = true
	}
	if len(next) == 0 {
		delete(q.low, auth.ID)
		return low
	}
	if q.low == nil {
		q.low = make(map[string]map[string]bool)
	}
	q.low[auth.ID] = next
	return low
}

func (q *modelRouteQuota) forget(id string) {
	q.mu.Lock()
	delete(q.low, id)
	delete(q.antigravity, id)
	delete(q.freeResets, id)
	q.mu.Unlock()
}
