package keybudget

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"
)

func TestAChildKeyIsKnownUntilItEndsOrExpires(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	keys := NewChildKeys()
	keys.SetParents([]string{"agents"})
	hash := sha256.Sum256([]byte("made-up child"))
	child := Child{ID: "thread-a", Parent: "agents", Label: "a thread", CapUSD: new(2.5), ExpiresAt: now.Add(time.Hour)}
	put := func(child Child) {
		t.Helper()
		if _, err := keys.Put(child, hash, now); err != nil {
			t.Fatal(err)
		}
	}
	state := func(want ChildState, at time.Time) {
		t.Helper()
		found, got := keys.Find(hash, at)
		if got != want {
			t.Errorf("state %v, want %v", got, want)
		}
		if want != ChildUnknown && (found.ID != "thread-a" || found.Parent != "agents" || *found.CapUSD != 2.5) {
			t.Errorf("child: %+v", found)
		}
	}
	state(ChildUnknown, now)
	put(child)
	state(ChildKnown, now)
	state(ChildKnown, child.ExpiresAt.Add(-time.Nanosecond))
	state(ChildEnded, child.ExpiresAt)
	child.Ended = true
	put(child)
	state(ChildEnded, now)
	child.Ended = false
	put(child)
	state(ChildKnown, now)
	keys.SetParents(nil)
	state(ChildUnknown, now)
}

func TestAChildKeyBelongsToOneParentAndOneID(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	keys := NewChildKeys()
	first, second := sha256.Sum256([]byte("first")), sha256.Sum256([]byte("second"))
	for _, step := range []struct {
		name, id, parent string
		hash             [sha256.Size]byte
		want             error
	}{
		{"new", "a", "agents", first, nil},
		{"again", "a", "agents", first, nil},
		{"another key for the id", "a", "agents", second, ErrChildKeyTaken},
		{"another id for the key", "b", "agents", first, ErrChildKeyTaken},
		{"another parent", "a", "long", first, ErrChildOfAnotherKey},
		{"another parent and key", "a", "long", second, ErrChildOfAnotherKey},
		{"another parent takes the key", "c", "long", first, ErrChildKeyTaken},
		{"the refused ones left nothing behind", "b", "long", second, nil},
	} {
		if _, err := keys.Put(Child{ID: step.id, Parent: step.parent, ExpiresAt: now.Add(time.Hour)}, step.hash, now); !errors.Is(err, step.want) {
			t.Errorf("%s: %v, want %v", step.name, err, step.want)
		}
	}
}

func TestAChildKeysUseOnlyGrows(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	keys := NewChildKeys()
	child := Child{ID: "a", Parent: "agents", CapUSD: new(3.0), ExpiresAt: now.Add(time.Hour)}
	hash := sha256.Sum256([]byte("first"))
	if _, err := keys.Put(child, hash, now); err != nil {
		t.Fatal(err)
	}
	keys.Book("a", ChildUse{USD: 1.25, Tokens: Tokens{Calls: 1}}, now)
	keys.Book("a", ChildUse{USD: 0.5, Tokens: Tokens{Calls: 1}}, now)
	keys.Book("nobody", ChildUse{USD: 9}, now)
	child.Ended = true
	if used, err := keys.Put(child, hash, now); err != nil || used != 1.75 {
		t.Errorf("put answers %v %v", used, err)
	}
	if used, limit := keys.Spent("a"); used != 1.75 || limit == nil || *limit != 3 {
		t.Errorf("spent %v of %v", used, limit)
	}
	if used, limit := keys.Spent("nobody"); used != 0 || limit != nil {
		t.Errorf("a child nobody knows spent %v of %v", used, limit)
	}
}
