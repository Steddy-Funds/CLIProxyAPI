package keybudget

import "time"

const (
	Window5h = "5h"
	Window7d = "7d"
)

type Level struct {
	Window   string
	Used     float64
	ResetsAt time.Time
}

type LoginLevels struct {
	AuthID, Index, Provider string

	Masked     string
	ReadAt     time.Time
	Levels     []Level
	RefilledAt time.Time

	GeminiLevels []Level

	FreeResetsKnown bool
	FreeResets      int
	FreeUntil       time.Time
}

type Deps struct {
	Enabled    func(authID string) bool
	ProviderOf func(authID string) string

	SignInNeededSince func(authID string) (since time.Time, needed bool)
	HeldByProvider    func(authID string) (reason string, since time.Time, held bool)
}
