package auth

import (
	"strings"
	"time"
)

func (m *Manager) ForgetQuotaReading(authID string, before time.Time) bool {
	authID = strings.TrimSpace(authID)
	if m == nil || authID == "" || before.IsZero() {
		return false
	}
	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	login := m.auths[authID]
	if login == nil {
		m.mu.Unlock()
		return false
	}
	if m.refilledAt == nil {
		m.refilledAt = make(map[string]time.Time)
	}
	if before.After(m.refilledAt[authID]) {
		m.refilledAt[authID] = before
	}
	if !login.forgetQuotaReadings(before) {
		m.mu.Unlock()
		return false
	}
	login.Generation++
	login.UpdatedAt = time.Now()
	snapshot := login.Clone()
	m.mu.Unlock()
	releaseMutation()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	return true
}

func (a *Auth) forgetQuotaReadings(before time.Time) bool {
	forgotten := a.Quota.forgetReading(before)
	for _, model := range a.ModelStates {
		if model != nil && model.Quota.forgetReading(before) {
			forgotten = true
		}
	}
	return forgotten
}

func (q *QuotaState) forgetReading(before time.Time) bool {
	if len(q.Signals) == 0 || !q.ObservedAt.Before(before) {
		return false
	}
	q.Signals, q.ObservedAt = nil, before
	return true
}
