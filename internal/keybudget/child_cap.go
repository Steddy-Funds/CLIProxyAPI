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
	count  int
	micros int64

	unbooked  int
	allBooked chan struct{}
}

var _ auth.ChildBudget = (*ChildCap)(nil)

func NewChildCap(children Children, ledger Ledger, afterBooked func(reached func())) *ChildCap {
	return &ChildCap{children: children, ledger: ledger, afterBooked: afterBooked, underWay: map[string]*childCalls{}}
}

func (c *ChildCap) AdmitChild(ctx context.Context, childID, parent string, providers []string, now time.Time) (end func(), denied *auth.ChildKeyDenied) {
	c.waitUntilEndedCallsAreBooked(ctx, childID)
	switch c.children.State(childID, now) {
	case ChildUnknown:
		return nil, auth.NewChildKeyUnknown()
	case ChildEnded:
		return nil, auth.NewChildKeyEnded()
	}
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
		runningCallsMayUseTheRest := microsOf(usedUSD) < microsOf(*capUSD)
		return nil, auth.NewChildKeySpent(usedUSD, *capUSD, runningCallsMayUseTheRest)
	}
	c.underWay[childID] = calls
	calls.count++
	calls.micros += expected
	return sync.OnceFunc(func() { c.end(ctx, childID, calls, expected) }), nil
}

func (c *ChildCap) end(ctx context.Context, childID string, calls *childCalls, expected int64) {
	c.mu.Lock()
	if calls.unbooked == 0 {
		calls.allBooked = make(chan struct{})
	}
	calls.unbooked++
	c.mu.Unlock()
	book := sync.OnceFunc(func() { c.afterBooked(func() { c.release(childID, calls, expected) }) })
	neverReported := time.AfterFunc(longestWaitForABooking, book)
	auth.WhenUseIsReported(ctx, func() {
		neverReported.Stop()
		book()
	})
}

func (c *ChildCap) release(childID string, calls *childCalls, expected int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls.count--
	calls.micros -= expected
	if calls.unbooked--; calls.unbooked == 0 {
		close(calls.allBooked)
		calls.allBooked = nil
	}
	if calls.count == 0 {
		delete(c.underWay, childID)
	}
}

func (c *ChildCap) waitUntilEndedCallsAreBooked(ctx context.Context, childID string) {
	c.mu.Lock()
	var allBooked chan struct{}
	if calls := c.underWay[childID]; calls != nil {
		allBooked = calls.allBooked
	}
	c.mu.Unlock()
	if allBooked == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, longestWaitForABooking)
	defer cancel()
	select {
	case <-allBooked:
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

func microsOf(usd float64) int64 {
	micros := math.Round(usd * 1e6)
	if micros >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(micros)
}
