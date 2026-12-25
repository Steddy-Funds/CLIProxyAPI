package keybudget

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	ChildKeyPrefix   = "sk-t3c-"
	ChildKeyMetadata = "child-key"
)

type ChildState int

const (
	ChildUnknown ChildState = iota
	ChildKnown
	ChildEnded
)

type Child struct {
	ID, Parent, Label string
	CapUSD            *float64
	ExpiresAt         time.Time
	Ended             bool
}

type ChildUse struct {
	Tokens        Tokens
	USD           float64
	UnpricedModel string
}

type Children interface {
	Find(keySHA256 [sha256.Size]byte, now time.Time) (Child, ChildState)
	Spent(childID string) (usedUSD float64, capUSD *float64)
	Book(childID string, use ChildUse, now time.Time)
	Refused(childID string, now time.Time)
}

type NoChildren struct{}

var (
	_ Children = NoChildren{}
	_ Children = (*ChildKeys)(nil)
)

func (NoChildren) Find([sha256.Size]byte, time.Time) (Child, ChildState) {
	return Child{}, ChildUnknown
}
func (NoChildren) Spent(string) (float64, *float64) { return 0, nil }
func (NoChildren) Book(string, ChildUse, time.Time) {}
func (NoChildren) Refused(string, time.Time)        {}

var (
	ErrChildOfAnotherKey = errors.New("key budgets: no such child key")
	ErrChildKeyTaken     = errors.New("key budgets: the id or the key belongs to another child key")
)

type ChildKeys struct {
	mu      sync.Mutex
	parents []string
	byID    map[string]*childRecord
	idOf    map[[sha256.Size]byte]string
}

type childRecord struct {
	child         Child
	keySHA256     [sha256.Size]byte
	usd           float64
	tokens        Tokens
	unpriced      []string
	refused       int64
	countingSince time.Time
}

func NewChildKeys() *ChildKeys {
	return &ChildKeys{byID: map[string]*childRecord{}, idOf: map[[sha256.Size]byte]string{}}
}

func (c *ChildKeys) SetParents(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parents = slices.Clone(names)
}

func (c *ChildKeys) Put(child Child, keySHA256 [sha256.Size]byte, now time.Time) (usedUSD float64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.byID[child.ID]
	if known != nil && known.child.Parent != child.Parent {
		return 0, ErrChildOfAnotherKey
	}
	if id, bound := c.idOf[keySHA256]; bound && id != child.ID || known != nil && known.keySHA256 != keySHA256 {
		return 0, ErrChildKeyTaken
	}
	if known == nil {
		known = &childRecord{keySHA256: keySHA256, countingSince: now}
		c.byID[child.ID], c.idOf[keySHA256] = known, child.ID
	}
	known.child = child.copy()
	return known.usd, nil
}

func (c Child) copy() Child {
	if c.CapUSD != nil {
		c.CapUSD = new(*c.CapUSD)
	}
	return c
}

func (c *ChildKeys) Find(keySHA256 [sha256.Size]byte, now time.Time) (Child, ChildState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.byID[c.idOf[keySHA256]]
	switch {
	case known == nil || !slices.Contains(c.parents, known.child.Parent):
		return Child{}, ChildUnknown
	case known.child.Ended || !now.Before(known.child.ExpiresAt):
		return known.child.copy(), ChildEnded
	}
	return known.child.copy(), ChildKnown
}

func (c *ChildKeys) Spent(childID string) (usedUSD float64, capUSD *float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known := c.byID[childID]; known != nil {
		return known.usd, known.child.copy().CapUSD
	}
	return 0, nil
}

func (c *ChildKeys) Book(childID string, use ChildUse, _ time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.byID[childID]
	if known == nil {
		return
	}
	known.tokens.add(use.Tokens)
	known.usd += max(0, use.USD)
	if at, listed := slices.BinarySearchFunc(known.unpriced, use.UnpricedModel, cmp.Compare); !listed && use.UnpricedModel != "" {
		known.unpriced = slices.Insert(known.unpriced, at, use.UnpricedModel)
	}
}

func (c *ChildKeys) Refused(childID string, _ time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known := c.byID[childID]; known != nil {
		known.refused++
	}
}
