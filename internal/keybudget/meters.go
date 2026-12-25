package keybudget

import (
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

type Meters struct {
	deps       Deps
	neighbours Neighbours
	now        func() time.Time

	mu            sync.Mutex
	levels        []LoginLevels
	untaught      bool
	teaching      bool
	teachingEnded *sync.Cond
}

func NewMeters(deps Deps, neighbours Neighbours, now func() time.Time) *Meters {
	m := &Meters{deps: deps, neighbours: neighbours.OrNone(), now: now}
	m.teachingEnded = sync.NewCond(&m.mu)
	return m
}

func (m *Meters) Set(levels []LoginLevels) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.levels, m.untaught = levels, levels != nil
	if m.untaught && !m.teaching {
		m.teaching = true
		go m.teach()
	}
}

func (m *Meters) teach() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.untaught {
		levels := m.levels
		m.untaught = false
		m.mu.Unlock()
		m.observe(levels)
		m.mu.Lock()
	}
	m.teaching = false
	m.teachingEnded.Broadcast()
}

func (m *Meters) observe(levels []LoginLevels) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("key budgets: learning the rates: panic: %v", recovered)
		}
	}()
	m.neighbours.Rates.Observe(levels, m.neighbours.Ledger, m.now())
}

func (m *Meters) WaitUntilTaught() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.teaching {
		m.teachingEnded.Wait()
	}
}

func (m *Meters) Levels() []LoginLevels {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.levels
}

func (m *Meters) ReadAt() (newest time.Time) {
	for _, login := range m.Levels() {
		if m.enabled(login) && login.ReadAt.After(newest) {
			newest = login.ReadAt
		}
	}
	return newest
}

func (m *Meters) enabled(login LoginLevels) bool {
	return m.deps.Enabled == nil || m.deps.Enabled(login.AuthID)
}

func (m *Meters) Logins(provider string, now time.Time) []LoginStatus {
	out := []LoginStatus{}
	for _, login := range m.Levels() {
		if login.Provider != provider {
			continue
		}
		status := LoginStatus{Login: login.Masked, Index: login.Index, Enabled: m.enabled(login)}
		if !login.ReadAt.IsZero() && now.Sub(login.ReadAt) <= staleAfter {
			for _, level := range login.Levels {
				if level.Window == Window7d {
					status.UsedPercent, status.ResetsAt = &level.Used, At(level.ResetsAt)
				}
			}
			status.FreeResets, status.FreeResetExpiresAt = &login.FreeResets, At(login.FreeUntil)
		}
		if usd, known := m.neighbours.Rates.PerPercent(login.Index, Window7d); known {
			outside := m.neighbours.Rates.OutsideUse(login.Index)
			status.USDPerPercent, status.OutsideUse = &usd, &outside
		}
		out = append(out, status)
	}
	return out
}

func (c CheckState) Status() *ErrorCheck {
	check := &ErrorCheck{Good: c.Good, Blocks: c.Blocks, Needed: c.Needed, Margin: c.Margin, FailingSince: At(c.FailingSince), OutsideUse: c.OutsideUse}
	if c.MarginThatPasses > 0 {
		check.MarginThatPasses = &c.MarginThatPasses
	}
	return check
}
