package usagehistory

import (
	"maps"
	"time"
)

const (
	// resetMoved is how far a reset time must move to be another window's.
	resetMoved = 10 * time.Minute
	// resetSlack allows for clocks that differ around a scheduled reset.
	resetSlack = 2 * time.Minute
	// minFall is the smallest fall, in percentage points, that is a reset and not
	// the provider recounting.
	minFall = 3
	// resetSettle is how long after a reset the headers of a response that was open
	// across it can still show the level before it.
	resetSettle = 6 * time.Hour
	// maxUnread is how long a busy login can go without a read of its usage endpoint.
	// Its headers leave out its free resets, and can leave out a window.
	maxUnread = 30 * time.Minute
)

type windowState struct {
	used       float64
	resetsAt   time.Time
	observedAt time.Time
	limited    bool      // the limit hit of this window is recorded
	handled    time.Time // the reset time whose scheduled reset is recorded
	resetAt    time.Time // when its last reset was seen
}

// loginState is what the log says about one login. It is rebuilt from the log at
// start, so an event fires once across restarts.
type loginState struct {
	windows    map[string]windowState
	attemptAt  time.Time
	observedAt time.Time
	endpointAt time.Time // the last reading that covers every window the login has
	freeResets *Record   // the last endpoint reading, when it showed a free reset left
	failures   int
	retryAt    time.Time
}

// advance applies one written record, live or replayed.
func (s *loginState) advance(rec Record) {
	if s.windows == nil {
		s.windows = make(map[string]windowState)
	}
	s.noteFreeResets(rec)
	switch rec.Kind {
	case KindGap:
		s.attemptAt = rec.At
		s.failures, s.retryAt = rec.Failures, rec.RetryAt
	case KindReset:
		w := s.windows[rec.Window]
		w.limited, w.resetAt = false, rec.ObservedAt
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
			w.limited = w.limited || window.full()
			s.windows[window.Name] = w
		}
	}
}

// noteFreeResets keeps what the last read of the usage endpoint says about free
// resets. A read that failed or did not say leaves them unknown.
func (s *loginState) noteFreeResets(rec Record) {
	if rec.Kind != KindGap && (rec.Kind != KindReading || rec.Source != SourceEndpoint) {
		return
	}
	s.freeResets = nil
	if rec.FreeResets != nil && *rec.FreeResets > 0 {
		s.freeResets = &rec
	}
}

// after is the state once records are written. The state itself stays as it is.
func (s *loginState) after(records []Record) *loginState {
	next := *s
	next.windows = maps.Clone(s.windows)
	for _, rec := range records {
		next.advance(rec)
	}
	return &next
}

// unread reports whether the usage endpoint has to be asked though the headers are
// fresh: it never answered, its last read failed, or the next poll would come too late.
func (s *loginState) unread(now time.Time, interval time.Duration) bool {
	return s.endpointAt.IsZero() || s.failures > 0 || now.Add(interval).Sub(s.endpointAt) > maxUnread
}

// eventOf starts the event a reading shows in one of its windows.
func eventOf(kind string, reading Record, window Window) Record {
	return Record{
		At: reading.At, Kind: kind, Login: reading.Login, Provider: reading.Provider, Auth: reading.Auth,
		ObservedAt: reading.ObservedAt, Window: window.Name, ResetsAt: window.ResetsAt, ToPercent: &window.UsedPercent,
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
		reset := ""
		if known {
			reset = last.resetKind(window, reading.ObservedAt)
		}
		if reset != "" {
			event := eventOf(KindReset, reading, window)
			event.Reset, event.WasResetsAt, event.FromPercent = reset, last.resetsAt, &last.used
			out = append(out, event)
		}
		if window.full() && (reset != "" || !last.limited) {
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
	if !observedAt.Before(w.resetsAt.Add(-resetSlack)) {
		handled := !w.handled.IsZero() && w.handled.Sub(w.resetsAt).Abs() <= resetMoved
		if !handled && (moved || fell >= minFall || (fell > 0 && next.ResetsAt.IsZero())) {
			return ResetScheduled
		}
		return ""
	}
	// An unused window has not begun: its reset time moves until the first use.
	if fell >= minFall || (moved && w.used > 0) {
		return ResetEarly
	}
	return ""
}

// mayPredateReset reports whether headers can show the level before the last reset:
// they come soon after it and are clearly above the level since.
func (w windowState) mayPredateReset(next Window, observedAt time.Time) bool {
	return !w.resetAt.IsZero() && observedAt.Sub(w.resetAt) < resetSettle && next.UsedPercent-w.used >= minFall
}

// refusals lists the limit hits that response headers alone prove: the provider
// refused a request in the window we know. The endpoint, whose windows are given when
// it answered, can be a point behind and never show it.
func (s *loginState) refusals(headers Record, endpoint []Window) []Record {
	var out []Record
	for _, window := range headers.Windows {
		last, known := s.windows[window.Name]
		if !known || !window.Limited || last.limited || last.resetsAt.IsZero() || !headers.ObservedAt.Before(last.resetsAt) ||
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

// contradicts reports whether response headers disagree with the last reading in a
// way only the usage endpoint can settle: an event, or values that can be older.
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
