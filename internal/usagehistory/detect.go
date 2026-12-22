package usagehistory

import "time"

const (
	// resetMoved is how far a reset time must move to be another window's.
	resetMoved = 10 * time.Minute
	// resetSlack allows for clocks that differ around a scheduled reset.
	resetSlack = 2 * time.Minute
	// minFall is the smallest fall, in percentage points, that is a reset and not
	// the provider recounting.
	minFall = 3
)

type windowState struct {
	used       float64
	resetsAt   time.Time
	observedAt time.Time
	limited    bool      // the limit hit of this window is recorded
	handled    time.Time // the reset time whose scheduled reset is recorded
}

// loginState is what the log says about one login. It is rebuilt from the log at
// start, so an event fires once across restarts.
type loginState struct {
	windows    map[string]windowState
	attemptAt  time.Time
	observedAt time.Time
	failures   int
	retryAt    time.Time
}

// advance applies one written record, live or replayed.
func (s *loginState) advance(rec Record) {
	if s.windows == nil {
		s.windows = make(map[string]windowState)
	}
	switch rec.Kind {
	case KindGap:
		s.attemptAt = rec.At
		s.failures, s.retryAt = rec.Failures, rec.RetryAt
	case KindReset:
		w := s.windows[rec.Window]
		w.limited = false
		if rec.Reset == ResetScheduled {
			w.handled = rec.WasResetsAt
		}
		s.windows[rec.Window] = w
	case KindLimit:
		w := s.windows[rec.Window]
		w.limited = true
		s.windows[rec.Window] = w
	case KindReading:
		s.attemptAt = rec.At
		if rec.ObservedAt.After(s.observedAt) {
			s.observedAt = rec.ObservedAt
		}
		if rec.Source == SourceEndpoint {
			s.failures, s.retryAt = 0, time.Time{}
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
			w.limited = w.limited || window.full()
			s.windows[window.Name] = w
		}
	}
}

// events lists the resets and limit hits a reading shows against the last one.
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
		base := Record{
			At: reading.At, Login: reading.Login, Provider: reading.Provider, Auth: reading.Auth,
			ObservedAt: reading.ObservedAt, Window: window.Name, ResetsAt: window.ResetsAt,
		}
		reset := ""
		if known {
			reset = last.resetKind(window, reading.ObservedAt)
		}
		if reset != "" {
			event := base
			event.Kind, event.Reset, event.WasResetsAt = KindReset, reset, last.resetsAt
			from, to := last.used, window.UsedPercent
			event.FromPercent, event.ToPercent = &from, &to
			out = append(out, event)
		}
		if window.full() && (reset != "" || !last.limited) {
			event := base
			event.Kind = KindLimit
			to := window.UsedPercent
			event.ToPercent = &to
			out = append(out, event)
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
	if !observedAt.Before(w.resetsAt.Add(-resetSlack)) {
		handled := !w.handled.IsZero() && w.handled.Sub(w.resetsAt).Abs() <= resetMoved
		if !handled && (moved || fell >= minFall || (fell > 0 && next.ResetsAt.IsZero())) {
			return ResetScheduled
		}
		return ""
	}
	if fell >= minFall || (moved && fell > 0) {
		return ResetEarly
	}
	return ""
}

// contradicts reports whether response headers disagree with the last reading in a
// way only the usage endpoint can settle: an event, or an older window's values.
func (s *loginState) contradicts(reading Record) bool {
	if len(s.events(reading)) > 0 {
		return true
	}
	if s == nil {
		return false
	}
	for _, window := range reading.Windows {
		last, known := s.windows[window.Name]
		if known && !window.ResetsAt.IsZero() && window.ResetsAt.Before(last.resetsAt.Add(-resetMoved)) {
			return true
		}
	}
	return false
}
