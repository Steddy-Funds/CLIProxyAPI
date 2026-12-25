package keybudget

import (
	"context"
	"errors"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Store keeps small JSON values under "kb:v1:".
type Store interface {
	Load(key string, into any) (found bool, err error)
	// Save is batched with the ledger's writes. A ttl of 0 keeps the value.
	Save(key string, value any, ttl time.Duration)
	// SaveNow returns once the value is on disk: redemption attempts, a day's bounds.
	SaveNow(ctx context.Context, key string, value any, ttl time.Duration) error
}

// Pots is what the limited keys share.
type Pots interface {
	Pot(provider string, now time.Time) PotState
}

// PotState is one provider's pot.
type PotState struct {
	Known              bool // false: no level or no rate, and nobody is limited there
	USD, CapUSD        float64
	PaceUSDPerHour     float64
	LimitedUSDLastHour float64
	OpensAt, LowSince  time.Time
}

// Controls is what the changes in force say.
type Controls interface {
	Mode(key string, now time.Time) string // a change's mode, else the file's
	LimitsOn(now time.Time) bool
	// ExtraUSD is what is left of the extras granted now. The gate serves from it
	// when the pot is empty.
	ExtraUSD(now time.Time) float64
	// Overspent books what limited and nitro keys used beyond the pot: extras, limits
	// off, nitro. At the day's bound the changes that allowed it end, by themselves.
	Overspent(key, provider string, usd float64, now time.Time)
	// Spare says whether spare keys may run there now. False on any doubt.
	Spare(provider string, now time.Time) bool
}

// Feed takes events.
type Feed interface {
	Add(Event) // fills in ID and At when empty; never blocks
}

// Neighbours are the parts of the budgets that one part may ask. A part that isn't
// there is the open side: every key is served, except a spare one.
type Neighbours struct {
	Ledger   Ledger
	Rates    Rates
	Store    Store
	Pots     Pots
	Controls Controls
	Feed     Feed
}

// OrNone replaces each part that is nil with one that does nothing.
func (n Neighbours) OrNone() Neighbours {
	if n.Ledger == nil {
		n.Ledger = NoLedger{}
	}
	if n.Rates == nil {
		n.Rates = NoRates{}
	}
	if n.Store == nil {
		n.Store = NoStore{}
	}
	if n.Pots == nil {
		n.Pots = NoPots{}
	}
	if n.Controls == nil {
		n.Controls = NoControls{}
	}
	if n.Feed == nil {
		n.Feed = NoFeed{}
	}
	return n
}

// ErrNoStore is what SaveNow returns when nothing can be kept.
var ErrNoStore = errors.New("key budgets: no store")

// NoStore keeps nothing. SaveNow says so, since its caller relies on the value.
type NoStore struct{}

// NoPots knows no pot.
type NoPots struct{}

// NoControls has no change in force and limits nobody. Keys gives the modes of the
// file; a key that isn't in it is free.
type NoControls struct{ Keys []config.KeyBudgetKey }

// NoFeed drops every event.
type NoFeed struct{}

var (
	_ Store    = NoStore{}
	_ Pots     = NoPots{}
	_ Controls = NoControls{}
	_ Feed     = NoFeed{}
)

func (NoStore) Load(string, any) (bool, error)  { return false, nil }
func (NoStore) Save(string, any, time.Duration) {}
func (NoStore) SaveNow(context.Context, string, any, time.Duration) error {
	return ErrNoStore
}

func (NoPots) Pot(string, time.Time) PotState { return PotState{} }

func (c NoControls) Mode(key string, _ time.Time) string {
	for _, listed := range c.Keys {
		if listed.Name == key {
			return listed.Mode
		}
	}
	return config.KeyBudgetModeFree
}
func (NoControls) LimitsOn(time.Time) bool                      { return false }
func (NoControls) ExtraUSD(time.Time) float64                   { return 0 }
func (NoControls) Overspent(string, string, float64, time.Time) {}
func (NoControls) Spare(string, time.Time) bool                 { return false }

func (NoFeed) Add(Event) {}
