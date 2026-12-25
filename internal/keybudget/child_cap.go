package keybudget

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const longestWaitForABooking = time.Second

type ChildCap struct {
	children    Children
	ledger      Ledger
	afterBooked func(reached func())

	mu       sync.Mutex
	underWay map[string]*childCalls
}

type childCalls struct {
	count   int
	micros  int64
	booking chan struct{}
}

var _ auth.ChildBudget = (*ChildCap)(nil)

func NewChildCap(children Children, ledger Ledger, afterBooked func(reached func())) *ChildCap {
	return &ChildCap{children: children, ledger: ledger, afterBooked: afterBooked, underWay: map[string]*childCalls{}}
}

func (c *ChildCap) AdmitChild(ctx context.Context, childID, parent string, providers []string, now time.Time) (end func(), denied *auth.ChildKeyDenied) {
	c.waitUntilEndedCallsAreBooked(ctx, childID)
	expected := c.expectedMicros(parent, providers, now)

	c.mu.Lock()
	defer c.mu.Unlock()
	calls := c.underWay[childID]
	if calls == nil {
		calls = &childCalls{}
	}
	usedUSD, capUSD := c.children.Spent(childID)
	if capUSD != nil && microsOf(usedUSD)+calls.micros >= microsOf(*capUSD) {
		c.children.Refused(childID, now)
		return nil, auth.NewChildKeySpent(usedUSD, *capUSD)
	}
	c.underWay[childID] = calls
	calls.count++
	calls.micros += expected
	return func() { c.end(childID, calls, expected) }, nil
}

func (c *ChildCap) end(childID string, calls *childCalls, expected int64) {
	booked := make(chan struct{})
	c.mu.Lock()
	calls.booking = booked
	c.mu.Unlock()
	c.afterBooked(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		defer close(booked)
		calls.count--
		calls.micros -= expected
		if calls.booking == booked {
			calls.booking = nil
		}
		if calls.count == 0 {
			delete(c.underWay, childID)
		}
	})
}

func (c *ChildCap) waitUntilEndedCallsAreBooked(ctx context.Context, childID string) {
	c.mu.Lock()
	var booking chan struct{}
	if calls := c.underWay[childID]; calls != nil {
		booking = calls.booking
	}
	c.mu.Unlock()
	if booking == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, longestWaitForABooking)
	defer cancel()
	select {
	case <-booking:
	case <-ctx.Done():
	}
}

func (c *ChildCap) expectedMicros(parent string, providers []string, now time.Time) int64 {
	var usd float64
	for _, provider := range providers {
		usd = max(usd, c.ledger.Recent(parent, provider, now))
	}
	if usd <= 0 {
		usd = unknownCallUSD
	}
	return microsOf(usd)
}

func microsOf(usd float64) int64 { return int64(math.Round(usd * 1e6)) }
