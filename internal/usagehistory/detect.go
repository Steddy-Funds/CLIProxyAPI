package usagehistory

import (
	"maps"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
)

const (
	resetMoved      = 10 * time.Minute
	clockDifference = 2 * time.Minute
	minFall         = 3
	resetSettle     = 6 * time.Hour
	maxUnread       = 30 * time.Minute
	maxFreeResetAge = time.Hour
)

type windowState struct {
	used          float64
	resetsAt      time.Time
	observedAt    time.Time
	limitRecorded bool
	resetRecorded time.Time
	resetSeenAt   time.Time
}

type loginState struct {
	windows        map[string]windowState
	attemptAt      time.Time
	observedAt     time.Time
	endpointAt     time.Time
	freeResetsRead *Record
	meters         meters
	failures       int
	retryAt        time.Time
}

var wholeLoginWindows = []string{keybudget.Window5h, keybudget.Window7d}

const geminiScope = ":gemini"

type meters struct {
	login      string
	windows    map[string]windowState
	gemini     []keybudget.Level
	observedAt time.Time
	refilledAt time.Time
}

func (m meters) with(rec Record) meters {
	if rec.Kind != KindReading || rec.Unconfirmed {
		return m
	}
	if m.login != rec.Login {
		m = meters{login: rec.Login}
	}
	if !rec.ObservedAt.After(m.observedAt) {
		return m
	}
	windows := make(map[string]windowState, len(wholeLoginWindows))
	for _, name := range wholeLoginWindows {
		last, known := m.windows[name]
		at := slices.IndexFunc(rec.Windows, func(window Window) bool { return window.Name == name })
		switch {
		case at >= 0:
			window := rec.Windows[at]
			if known && last.resetKind(window, rec.ObservedAt) == ResetEarly {
				m.refilledAt = rec.ObservedAt
			}
			windows[name] = windowState{used: window.UsedPercent, resetsAt: window.ResetsAt, observedAt: rec.ObservedAt}
		case known && rec.Source != SourceEndpoint && rec.ObservedAt.Sub(last.observedAt) <= maxUnread:
			windows[name] = last
		}
	}
	m.windows, m.gemini, m.observedAt = windows, geminiLevels(rec), rec.ObservedAt
	return m
}

func geminiLevels(rec Record) (levels []keybudget.Level) {
	for _, length := range wholeLoginWindows {
		at := slices.IndexFunc(rec.Windows, func(window Window) bool { return window.Name == length+geminiScope })
		if at >= 0 {
			levels = append(levels, keybudget.Level{Window: length, Used: rec.Windows[at].UsedPercent, ResetsAt: rec.Windows[at].ResetsAt})
		}
	}
	return levels
}

func (m meters) fill(login *keybudget.LoginLevels) {
	login.ReadAt, login.RefilledAt, login.GeminiLevels = m.observedAt, m.refilledAt, m.gemini
	for _, name := range wholeLoginWindows {
		if window, known := m.windows[name]; known {
			login.Levels = append(login.Levels, keybudget.Level{Window: name, Used: window.used, ResetsAt: window.resetsAt})
			if window.observedAt.Before(login.ReadAt) {
				login.ReadAt = window.observedAt
			}
		}
	}
}

func (s *loginState) advance(rec Record) {
	if s.windows == nil {
		s.windows = make(map[string]windowState)
	}
	s.note(rec)
	switch rec.Kind {
	case KindGap:
		s.attemptAt = rec.At
		s.failures, s.retryAt = rec.Failures, rec.RetryAt
	case KindReset:
		w := s.windows[rec.Window]
		w.limitRecorded, w.resetSeenAt = false, rec.ObservedAt
		if rec.Reset == ResetScheduled {
			w.resetRecorded = rec.WasResetsAt
		}
		s.windows[rec.Window] = w
	case KindLimit:
		w := s.windows[rec.Window]
		w.limitRecorded = true
		s.windows[rec.Window] = w
	case KindReading:
		s.attemptAt = rec.At
		if rec.ObservedAt.After(s.observedAt) {
			s.observedAt = rec.ObservedAt
		}
		if rec.Source == SourceEndpoint {
			s.failures, s.retryAt, s.endpointAt = 0, time.Time{}, rec.ObservedAt
		}
		if rec.Unconfirmed {
			return
		}
		for _, window := range rec.Windows {
			w := s.windows[window.Name]
			if !rec.ObservedAt.After(w.observedAt) {
				continue
			}
			w.used, w.resetsAt, w.observedAt = window.UsedPercent, window.ResetsAt, rec.ObservedAt
			w.limitRecorded = w.limitRecorded || window.full()
			s.windows[window.Name] = w
		}
	}
}

func (s *loginState) note(rec Record) {
	s.noteFreeResets(rec)
	s.meters = s.meters.with(rec)
}

func (s *loginState) noteFreeResets(rec Record) {
	if rec.Kind != KindGap && (rec.Kind != KindReading || rec.Source != SourceEndpoint) {
		return
	}
	s.freeResetsRead = nil
	if rec.FreeResets != nil {
		s.freeResetsRead = &rec
	}
}

func (s *loginState) freeResetsOf(login string) *Record {
	if s == nil || s.freeResetsRead == nil || s.freeResetsRead.Login != login {
		return nil
	}
	return s.freeResetsRead
}

func (s *loginState) after(records []Record) *loginState {
	next := *s
	next.windows = maps.Clone(s.windows)
	for _, rec := range records {
		next.advance(rec)
	}
	return &next
}

func (s *loginState) needsEndpoint(now time.Time, interval time.Duration) bool {
	return s.endpointAt.IsZero() || s.failures > 0 || now.Add(interval).Sub(s.endpointAt) > maxUnread
}

func eventOf(kind string, reading Record, window Window) Record {
	return Record{
		At: reading.At, Kind: kind, Login: reading.Login, Provider: reading.Provider, Auth: reading.Auth,
		ObservedAt: reading.ObservedAt, Window: window.Name, ResetsAt: window.ResetsAt, ToPercent: &window.UsedPercent,
	}
}

func (s *loginState) events(reading Record) []Record {
	var out []Record
	for _, window := range reading.Windows {
		var last windowState
		known := false
		if s != nil {
			last, known = s.windows[window.Name]
		}
		if known && !reading.ObservedAt.After(last.observedAt) {
			continue
		}
		reset := ""
		if known {
			reset = last.resetKind(window, reading.ObservedAt)
		}
		if reset != "" {
			event := eventOf(KindReset, reading, window)
			event.Reset, event.WasResetsAt, event.FromPercent = reset, last.resetsAt, &last.used
			out = append(out, event)
		}
		if window.full() && (reset != "" || !last.limitRecorded) {
			out = append(out, eventOf(KindLimit, reading, window))
		}
	}
	return out
}

func (w windowState) resetKind(next Window, observedAt time.Time) string {
	fell := w.used - next.UsedPercent
	if w.resetsAt.IsZero() {
		if fell >= minFall {
			return ResetUnknown
		}
		return ""
	}
	moved := next.ResetsAt.After(w.resetsAt.Add(resetMoved))
	if !observedAt.Before(w.resetsAt.Add(-clockDifference)) {
		recorded := !w.resetRecorded.IsZero() && w.resetRecorded.Sub(w.resetsAt).Abs() <= resetMoved
		if !recorded && (moved || fell >= minFall || (fell > 0 && next.ResetsAt.IsZero())) {
			return ResetScheduled
		}
		return ""
	}
	windowHadBegun := w.used > 0
	if fell >= minFall || (moved && windowHadBegun) {
		return ResetEarly
	}
	return ""
}

func (w windowState) mayPredateReset(next Window, observedAt time.Time) bool {
	return !w.resetSeenAt.IsZero() && observedAt.Sub(w.resetSeenAt) < resetSettle && next.UsedPercent-w.used >= minFall
}

func (s *loginState) refusals(headers Record, endpoint []Window) []Record {
	var out []Record
	for _, window := range headers.Windows {
		last, known := s.windows[window.Name]
		if !known || !window.Limited || last.limitRecorded || last.resetsAt.IsZero() || !headers.ObservedAt.Before(last.resetsAt) ||
			window.ResetsAt.Sub(last.resetsAt).Abs() > resetMoved {
			continue
		}
		if last.mayPredateReset(window, headers.ObservedAt) && !agrees(endpoint, window) {
			continue
		}
		out = append(out, eventOf(KindLimit, headers, window))
	}
	return out
}

func agrees(windows []Window, window Window) bool {
	for _, other := range windows {
		if other.Name == window.Name {
			return window.UsedPercent-other.UsedPercent < minFall
		}
	}
	return false
}

func (s *loginState) contradicts(reading Record) bool {
	if len(s.events(reading)) > 0 {
		return true
	}
	if s == nil {
		return false
	}
	for _, window := range reading.Windows {
		last, known := s.windows[window.Name]
		if !known {
			continue
		}
		if !window.ResetsAt.IsZero() && window.ResetsAt.Before(last.resetsAt.Add(-resetMoved)) ||
			last.mayPredateReset(window, reading.ObservedAt) {
			return true
		}
	}
	return false
}
