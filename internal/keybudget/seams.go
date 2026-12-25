package keybudget

import (
	"context"
	"errors"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type Store interface {
	Load(key string, into any) (found bool, err error)
	Save(key string, value any, ttl time.Duration)
	SaveNow(ctx context.Context, key string, value any, ttl time.Duration) error
}

type Pots interface {
	Pot(provider string, now time.Time) PotState
}

type PotState struct {
	Known              bool
	Servable           bool
	USD, CapUSD        float64
	PaceUSDPerHour     float64
	LimitedUSDLastHour float64
	OpensAt, LowSince  time.Time
	ServableAt         time.Time
}

type Controls interface {
	Mode(key string, now time.Time) string
	LimitsOn(now time.Time) bool
	ExtraUSD(now time.Time) float64
	Overspent(key, provider string, usd float64, now time.Time)
	Spare(provider string, now time.Time) bool
}

type Feed interface {
	Add(Event)
}

type Neighbours struct {
	Ledger   Ledger
	Rates    Rates
	Store    Store
	Pots     Pots
	Controls Controls
	Feed     Feed
	Children Children
}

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
	if n.Children == nil {
		n.Children = NoChildren{}
	}
	return n
}

var ErrNoStore = errors.New("key budgets: no store")

type NoStore struct{}

type NoPots struct{}

type NoControls struct{ Keys []config.KeyBudgetKey }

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
