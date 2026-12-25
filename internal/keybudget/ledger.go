// Package keybudget keeps what every client key uses and, from that and the
// logins' usage levels, what each key may still use.
package keybudget

import (
	"context"
	"time"
)

// OtherKey is the name of every client key that the names file doesn't have.
const OtherKey = "other"

// EntryKey says whose use an entry is: one key on one login with one model in one
// hour.
type EntryKey struct {
	Hour     int64  // unix time of the hour, UTC
	Key      string // name, never the key or its hash
	Provider string // the one that served the call
	Login    string // the login's auth index, never an email
	Model    string // upstream model ID
	Band     uint8  // prompt size: 0 up to 100k, 1 up to 200k, 2 up to 272k, 3 above
	Tier     string // what else changes the price: "", "fast", "priority"
}

// Tokens counts what the calls of an entry used. The classes don't overlap, and
// reasoning is in Output.
type Tokens struct {
	Calls        int64
	Uncached     int64
	CacheRead    int64
	CacheWrite5m int64
	CacheWrite1h int64
	Output       int64
	Unclassified int64 // priced as uncached input
	WebSearches  int64
	Failed       int64 // calls among Calls that failed
}

// Ledger is the use of every key, by the hour.
type Ledger interface {
	// Add only touches memory and never waits for the disk.
	Add(EntryKey, Tokens)
	// Sum prices what matches, at today's prices.
	Sum(filter Filter, now time.Time) Spend
	// Recent returns the key's 90th-percentile cost of a call on a provider, for a
	// reservation.
	Recent(key, provider string, now time.Time) float64
	Flush(context.Context) error
}

// Filter picks entries. An empty field matches everything. Since is included and
// Until is not.
type Filter struct {
	Key, Provider, Login string
	Since, Until         time.Time
}

// Spend is what matched. Dollars are at API list price, and rounded only where
// they are shown.
type Spend struct {
	Calls  int64
	Tokens Tokens
	USD    float64
}

// NoLedger keeps nothing and sums to nothing.
type NoLedger struct{}

var _ Ledger = NoLedger{}

func (NoLedger) Add(EntryKey, Tokens)                     {}
func (NoLedger) Sum(Filter, time.Time) Spend              { return Spend{} }
func (NoLedger) Recent(string, string, time.Time) float64 { return 0 }
func (NoLedger) Flush(context.Context) error              { return nil }

