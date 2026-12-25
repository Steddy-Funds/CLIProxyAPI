package keybudget

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	ChildKeyPrefix   = util.ChildKeyPrefix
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
	State(childID string, now time.Time) ChildState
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
func (NoChildren) State(string, time.Time) ChildState { return ChildUnknown }
func (NoChildren) Spent(string) (float64, *float64)   { return 0, nil }
func (NoChildren) Book(string, ChildUse, time.Time)   {}
func (NoChildren) Refused(string, time.Time)          {}

var (
	ErrChildOfAnotherKey  = errors.New("key budgets: no such child key")
	ErrChildKeyTaken      = errors.New("key budgets: the id or the key belongs to another child key")
	ErrChildKeysNotLoaded = errors.New("key budgets: the child keys aren't read yet")
)

const (
	childIndexKey = "children"

	longestChildTTL = 10 * 365 * 24 * time.Hour
)

func childStoreKey(id string) string { return "child:" + id }

type ChildKeys struct {
	store   *KV
	process string

	writing sync.Mutex

	mu           sync.Mutex
	parents      []string
	byID         map[string]*childRecord
	idOf         map[[sha256.Size]byte]string
	changes      uint64
	loaded       bool
	usable       bool
	unsavedIndex bool
	unsynced     bool
	writtenTo    kvstore.KVClient
}

type childRecord struct {
	child         Child
	keySHA256     [sha256.Size]byte
	usd           float64
	tokens        Tokens
	unpriced      []string
	refused       int64
	countingSince time.Time
	lastPut       time.Time

	lastChange uint64
	unsaved    bool
}

type storedChild struct {
	Parent        string    `json:"parent"`
	Label         string    `json:"label"`
	KeySHA256     string    `json:"key_sha256"`
	CapUSD        *float64  `json:"cap_usd"`
	ExpiresAt     time.Time `json:"expires_at"`
	Ended         bool      `json:"ended"`
	CountingSince time.Time `json:"counting_since"`
	LastPut       time.Time `json:"last_put"`

	USD          float64  `json:"usd"`
	Calls        int64    `json:"calls"`
	Failed       int64    `json:"failed"`
	Uncached     int64    `json:"uncached"`
	CacheRead    int64    `json:"cache_read"`
	CacheWrite5m int64    `json:"cache_write_5m"`
	CacheWrite1h int64    `json:"cache_write_1h"`
	Output       int64    `json:"output"`
	Unclassified int64    `json:"unclassified"`
	WebSearches  int64    `json:"web_searches"`
	Unpriced     []string `json:"unpriced"`
	Refused      int64    `json:"refused"`
}

func NewChildKeys() *ChildKeys {
	keys := newStoredChildKeys(nil)
	keys.loaded, keys.usable = true, true
	return keys
}

func newStoredChildKeys(store *KV) *ChildKeys {
	return &ChildKeys{store: store, process: rand.Text(), byID: map[string]*childRecord{}, idOf: map[[sha256.Size]byte]string{}}
}

func (c *ChildKeys) SetParents(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parents = slices.Clone(names)
}

func (c *ChildKeys) Put(child Child, keySHA256 [sha256.Size]byte, now time.Time) (usedUSD float64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.usable {
		return 0, ErrChildKeysNotLoaded
	}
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
		c.unsavedIndex = true
	}
	known.child, known.lastPut = child.copy(), now
	c.changed(known)
	return known.usd, nil
}

func (c *ChildKeys) changed(known *childRecord) {
	c.changes++
	known.lastChange, known.unsaved = c.changes, true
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
	state := c.stateOf(known, now)
	if state == ChildUnknown {
		return Child{}, ChildUnknown
	}
	return known.child.copy(), state
}

func (c *ChildKeys) State(childID string, now time.Time) ChildState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateOf(c.byID[childID], now)
}

func (c *ChildKeys) stateOf(known *childRecord, now time.Time) ChildState {
	switch {
	case known == nil || !slices.Contains(c.parents, known.child.Parent):
		return ChildUnknown
	case known.child.Ended || !now.Before(known.child.ExpiresAt):
		return ChildEnded
	}
	return ChildKnown
}

func (c *ChildKeys) canTell() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usable || len(c.parents) == 0
}

func (c *ChildKeys) hasParents() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.parents) > 0
}

func (c *ChildKeys) inUse() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.parents) > 0 || len(c.byID) > 0 || c.unsavedIndex || c.unsynced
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
	c.changed(known)
}

func (c *ChildKeys) Refused(childID string, _ time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known := c.byID[childID]; known != nil {
		known.refused++
		c.changed(known)
	}
}

func (c *ChildKeys) ChangedSince(cursor, parent string, now time.Time) (keys []ChildKeyStatus, next string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.usable {
		return nil, "", ErrChildKeysNotLoaded
	}
	seen, stillGood := c.changesSeen(cursor, parent)
	keys = []ChildKeyStatus{}
	for _, id := range slices.Sorted(maps.Keys(c.byID)) {
		known := c.byID[id]
		if known.child.Parent != parent || stillGood && known.lastChange <= seen || !stillGood && !now.Before(known.child.ExpiresAt) {
			continue
		}
		keys = append(keys, known.status())
	}
	return keys, c.cursorsOf(parent) + strconv.FormatUint(c.changes, 10), nil
}

func (c *ChildKeys) cursorsOf(parent string) string {
	sum := sha256.Sum256([]byte(c.process + parent))
	return hex.EncodeToString(sum[:8]) + "-"
}

func (c *ChildKeys) changesSeen(cursor, parent string) (seen uint64, stillGood bool) {
	number, ofThisProcess := strings.CutPrefix(cursor, c.cursorsOf(parent))
	seen, err := strconv.ParseUint(number, 10, 64)
	return seen, ofThisProcess && err == nil && seen <= c.changes
}

func (r *childRecord) status() ChildKeyStatus {
	child := r.child.copy()
	return ChildKeyStatus{
		ID: child.ID, Label: child.Label, CapUSD: child.CapUSD, ExpiresAt: child.ExpiresAt.UTC(), Ended: child.Ended,
		UsedUSD: r.usd, Calls: r.tokens.Calls,
		Tokens: ChildKeyTokens{
			Input: r.tokens.Uncached, CachedInput: r.tokens.CacheRead,
			CacheWrite5m: r.tokens.CacheWrite5m, CacheWrite1h: r.tokens.CacheWrite1h, Output: r.tokens.Output,
		},
		UnpricedModels: append([]string{}, r.unpriced...), Refused: r.refused, CountingSince: r.countingSince.UTC(),
	}
}

func (c *ChildKeys) Load(ctx context.Context, now time.Time) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	return c.load(ctx, now)
}

func (c *ChildKeys) load(ctx context.Context, now time.Time) error {
	c.mu.Lock()
	loaded := c.loaded
	c.mu.Unlock()
	if loaded {
		return nil
	}
	client, err := c.store.current()
	if errors.Is(err, errNoKVStore) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.usable = true
		return nil
	}
	if err != nil {
		return err
	}
	ids, err := storedChildIDs(ctx, client)
	if err != nil {
		return err
	}
	read := make(map[string]*childRecord, len(ids))
	for _, id := range ids {
		known, errRead := readChild(ctx, client, id)
		if errRead != nil {
			if !errors.Is(errRead, errUnreadableValue) {
				return errRead
			}
			log.Warnf("key budgets: one stored child key can't be read: %v", errRead)
			continue
		}
		if known != nil && !known.forgottenAt(now) {
			read[id] = known
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, known := range read {
		_, sameKey := c.idOf[known.keySHA256]
		if c.byID[id] == nil && !sameKey {
			c.byID[id], c.idOf[known.keySHA256] = known, id
			c.changes++
			known.lastChange = c.changes
		}
	}
	c.loaded, c.usable, c.writtenTo = true, true, client
	c.unsavedIndex = c.unsavedIndex || len(c.byID) != len(ids)
	return nil
}

func storedChildIDs(ctx context.Context, client kvstore.KVClient) (ids []string, err error) {
	_, err = readChildValue(ctx, client, childIndexKey, &ids)
	if errors.Is(err, errUnreadableValue) {
		log.Warnf("key budgets: the list of child keys can't be read, so it starts again: %v", err)
		return nil, nil
	}
	return ids, err
}

func readChildValue(ctx context.Context, client kvstore.KVClient, key string, into any) (found bool, err error) {
	encoded, found, err := client.KVGet(ctx, storePrefix+key)
	if errors.Is(err, kvstore.ErrCorruptedEntry) {
		return false, fmt.Errorf("%w: %w", errUnreadableValue, err)
	}
	if err != nil || !found {
		return false, err
	}
	return true, decodeValue(encoded, into)
}

func readChild(ctx context.Context, client kvstore.KVClient, id string) (*childRecord, error) {
	var stored storedChild
	if found, err := readChildValue(ctx, client, childStoreKey(id), &stored); err != nil || !found {
		return nil, err
	}
	hash, ok := ParseKeySHA256(stored.KeySHA256)
	if !ok {
		return nil, errUnreadableValue
	}
	return &childRecord{
		child: Child{
			ID: id, Parent: stored.Parent, Label: stored.Label,
			CapUSD: stored.CapUSD, ExpiresAt: stored.ExpiresAt, Ended: stored.Ended,
		},
		keySHA256: hash, countingSince: stored.CountingSince, lastPut: stored.LastPut,
		usd: stored.USD, unpriced: stored.Unpriced, refused: stored.Refused,
		tokens: Tokens{
			Calls: stored.Calls, Failed: stored.Failed, Uncached: stored.Uncached, CacheRead: stored.CacheRead,
			CacheWrite5m: stored.CacheWrite5m, CacheWrite1h: stored.CacheWrite1h, Output: stored.Output,
			Unclassified: stored.Unclassified, WebSearches: stored.WebSearches,
		},
	}, nil
}

func (r *childRecord) stored() storedChild {
	child, tokens := r.child.copy(), r.tokens
	return storedChild{
		Parent: child.Parent, Label: child.Label, KeySHA256: hex.EncodeToString(r.keySHA256[:]),
		CapUSD: child.CapUSD, ExpiresAt: child.ExpiresAt, Ended: child.Ended,
		CountingSince: r.countingSince, LastPut: r.lastPut, USD: r.usd, Unpriced: slices.Clone(r.unpriced), Refused: r.refused,
		Calls: tokens.Calls, Failed: tokens.Failed, Uncached: tokens.Uncached, CacheRead: tokens.CacheRead,
		CacheWrite5m: tokens.CacheWrite5m, CacheWrite1h: tokens.CacheWrite1h, Output: tokens.Output,
		Unclassified: tokens.Unclassified, WebSearches: tokens.WebSearches,
	}
}

func (r *childRecord) keptFor(now time.Time) time.Duration {
	from := r.child.ExpiresAt
	if r.lastPut.After(from) {
		from = r.lastPut
	}
	return min(from.Sub(now), longestChildTTL) + keepFor
}

func (r *childRecord) forgottenAt(now time.Time) bool { return r.keptFor(now) <= 0 }

func ParseKeySHA256(text string) (hash [sha256.Size]byte, ok bool) {
	decoded, err := hex.DecodeString(text)
	if err != nil || len(decoded) != sha256.Size {
		return hash, false
	}
	return [sha256.Size]byte(decoded), true
}

func (c *ChildKeys) SaveNow(ctx context.Context, childID string, now time.Time) error {
	return c.save(ctx, now, func(id string) bool { return id == childID }, true)
}

func (c *ChildKeys) Flush(ctx context.Context, now time.Time) error {
	return c.save(ctx, now, func(string) bool { return true }, false)
}

func (c *ChildKeys) save(ctx context.Context, now time.Time, wanted func(id string) bool, durably bool) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	if err := c.load(ctx, now); err != nil {
		return err
	}
	c.forgetOld(now)
	if c.store == nil {
		return nil
	}
	client, err := c.store.current()
	if errors.Is(err, errNoKVStore) {
		return nil
	}
	if err != nil {
		return err
	}
	ids, records, ttls := c.takeUnsaved(client, now, wanted)
	if ids != nil {
		if err = setChildValue(ctx, client, childIndexKey, ids, 0); err != nil {
			c.markUnsaved(true, slices.Collect(maps.Keys(records)))
			return err
		}
	}
	var failed error
	for id, record := range records {
		if err = setChildValue(ctx, client, childStoreKey(id), record, ttls[id]); err != nil {
			failed = errors.Join(failed, err)
			c.markUnsaved(false, []string{id})
		}
	}
	if failed != nil || !durably && !c.syncIsDue() {
		return failed
	}
	if syncer, ok := client.(interface{ KVSync(context.Context) error }); ok {
		failed = syncer.KVSync(ctx)
	}
	c.synced(failed == nil)
	if failed != nil {
		c.markUnsaved(true, c.idsOf(wanted))
	}
	return failed
}

func (c *ChildKeys) syncIsDue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unsynced
}

func (c *ChildKeys) synced(done bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unsynced = !done || c.unsynced && c.isAnyUnsaved()
}

func (c *ChildKeys) isAnyUnsaved() bool {
	for _, known := range c.byID {
		if known.unsaved {
			return true
		}
	}
	return c.unsavedIndex
}

func (c *ChildKeys) idsOf(wanted func(id string) bool) (ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.byID {
		if wanted(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *ChildKeys) forgetOld(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, known := range c.byID {
		if known.forgottenAt(now) {
			delete(c.byID, id)
			delete(c.idOf, known.keySHA256)
			c.unsavedIndex = true
		}
	}
}

func setChildValue(ctx context.Context, client kvstore.KVClient, key string, value any, ttl time.Duration) error {
	encoded, err := encodeValue(value)
	if err != nil {
		return err
	}
	err = setValue(ctx, client, key, encoded, ttl)
	if !errors.Is(err, kvstore.ErrCorruptedEntry) {
		return err
	}
	if _, err = client.KVDel(ctx, storePrefix+key); err != nil {
		return fmt.Errorf("replace %s: %w", key, err)
	}
	return setValue(ctx, client, key, encoded, ttl)
}

func (c *ChildKeys) takeUnsaved(client kvstore.KVClient, now time.Time, wanted func(id string) bool) (ids []string, records map[string]storedChild, ttls map[string]time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	anotherStore := c.writtenTo != nil && c.writtenTo != client
	c.writtenTo = client
	c.unsavedIndex = c.unsavedIndex || anotherStore
	records, ttls = map[string]storedChild{}, map[string]time.Duration{}
	for id, known := range c.byID {
		known.unsaved = known.unsaved || anotherStore
		if known.unsaved && wanted(id) {
			records[id], ttls[id] = known.stored(), known.keptFor(now)
			known.unsaved = false
		}
	}
	if c.unsavedIndex {
		c.unsavedIndex = false
		ids = append([]string{}, slices.Sorted(maps.Keys(c.byID))...)
	}
	return ids, records, ttls
}

func (c *ChildKeys) markUnsaved(index bool, ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unsavedIndex = c.unsavedIndex || index
	for _, id := range ids {
		if known := c.byID[id]; known != nil {
			known.unsaved = true
		}
	}
}
