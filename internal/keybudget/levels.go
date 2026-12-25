package keybudget

import "time"

// Windows of a whole login.
const (
	Window5h = "5h"
	Window7d = "7d"
)

// Level is how much of one whole-login window is used.
type Level struct {
	Window   string    // Window5h or Window7d
	Used     float64   // percent
	ResetsAt time.Time // zero: unknown
}

// LoginLevels is the last reading of one login.
type LoginLevels struct {
	AuthID, Index, Provider string

	Masked     string // "a…@example.com": usagehistory masks it and keeps the full email
	ReadAt     time.Time
	Levels     []Level
	FreeResets int
	FreeUntil  time.Time // the latest expiry; zero: never
	RefilledAt time.Time // last early refill seen
}

// Deps is what the budgets need from the rest of the server.
type Deps struct {
	// Enabled answers live whether the login is enabled in the dashboard.
	Enabled func(authID string) bool
}
