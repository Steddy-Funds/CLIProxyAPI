// Package usagehistory polls each login's usage limits on an interval and keeps
// the readings, resets and limit hits in a size-capped, append-only log. It runs
// beside inference: routing learns from it which logins have a free reset left, and
// nothing else, and no failure here reaches a request.
package usagehistory

import (
	"math"
	"time"
)

// Record kinds.
const (
	KindReading = "reading"
	KindGap     = "gap"
	KindReset   = "reset"
	KindLimit   = "limit"
)

// Reading sources.
const (
	SourceHeaders  = "response-headers"
	SourceEndpoint = "usage-endpoint"
)

// Reset kinds. ResetUnknown is a fall in a window whose reset time was not known.
const (
	ResetScheduled = "scheduled"
	ResetEarly     = "early"
	ResetUnknown   = "unknown"
)

// Window is one usage limit as the provider reported it. Name is the window's
// length ("5h", "7d"), with the scope of a narrower limit after a colon.
type Window struct {
	Name        string    `json:"name"`
	UsedPercent float64   `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	Limited     bool      `json:"limited,omitzero"`
}

func (w Window) full() bool { return w.Limited || w.UsedPercent >= 100 }

// Record is one line of the log. It holds no credential: Login is the account's
// email, or its credential index when it has none.
type Record struct {
	Seq        uint64    `json:"seq"`
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
	Login      string    `json:"login"`
	Provider   string    `json:"provider"`
	Auth       string    `json:"auth"`
	ObservedAt time.Time `json:"observed_at,omitzero"`

	// Readings. Unconfirmed marks headers that contradict the last reading: they set
	// no level, and make no event but the hit of a limit that refused a request.
	Source      string   `json:"source,omitzero"`
	Windows     []Window `json:"windows,omitzero"`
	Unconfirmed bool     `json:"unconfirmed,omitzero"`

	// Usage-endpoint readings: the free resets the login can redeem, nil when the
	// answer did not say, and the latest expiry among them, zero when one never expires.
	FreeResets      *int      `json:"free_resets,omitzero"`
	FreeResetsUntil time.Time `json:"free_resets_until,omitzero"`

	// Resets and limit hits.
	Window      string    `json:"window,omitzero"`
	Reset       string    `json:"reset,omitzero"`
	FromPercent *float64  `json:"from_percent,omitzero"`
	ToPercent   *float64  `json:"to_percent,omitzero"`
	WasResetsAt time.Time `json:"was_resets_at,omitzero"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`

	// Gaps.
	Reason   string    `json:"reason,omitzero"`
	Failures int       `json:"failures,omitzero"`
	RetryAt  time.Time `json:"retry_at,omitzero"`
}

func (r Record) loginKey() string { return r.Provider + "/" + r.Auth }

func roundPercent(value float64) float64 { return math.Round(value*100) / 100 }

func validPercent(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

// wholeSecond drops the sub-second jitter providers put on one and the same reset.
func wholeSecond(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Round(time.Second)
}
