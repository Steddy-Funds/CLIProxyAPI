package keybudget

import "time"

// Rates learns what a percent of a login's window is worth in list dollars, and
// checks how well that predicts.
type Rates interface {
	Observe(levels []LoginLevels, ledger Ledger, now time.Time)
	PerPercent(login, window string) (usd float64, known bool)
	Check(provider string) CheckState
}

// CheckState is the error check of one provider. The zero value has seen nothing.
type CheckState struct {
	Blocks int // seen, of the latest ones that count
	Good   int // of those, predicted within the margin
	Needed int // good ones it takes
	Ready  bool
	Margin float64
	// MarginThatPasses is the smallest margin the check would pass with. Zero:
	// unknown.
	MarginThatPasses float64
	// FailingSince is when a provider that enforces stopped passing. Zero: it
	// passes, or doesn't enforce.
	FailingSince time.Time
}

// NoRates knows no rate and passes no check.
type NoRates struct{}

var _ Rates = NoRates{}

func (NoRates) Observe([]LoginLevels, Ledger, time.Time)  {}
func (NoRates) PerPercent(string, string) (float64, bool) { return 0, false }
func (NoRates) Check(string) CheckState                   { return CheckState{} }

