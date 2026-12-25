package keybudget

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const childKeysLoadTimeout = 2 * time.Second

func HoldsAChildKey(text string) bool { return strings.Contains(text, ChildKeyPrefix) }

type clientKey struct {
	key    string
	source string
}

func childKeysIn(r *http.Request) (keys []clientKey) {
	add := func(source string, values []string) {
		for _, value := range values {
			for {
				start := strings.Index(value, ChildKeyPrefix)
				if start < 0 {
					break
				}
				value = value[start:]
				end := strings.IndexFunc(value, func(char rune) bool { return char <= ' ' || char == ',' || char == ';' })
				if end < 0 {
					end = len(value)
				}
				found := clientKey{key: value[:end], source: source}
				if !slices.ContainsFunc(keys, func(earlier clientKey) bool { return earlier.key == found.key }) {
					keys = append(keys, found)
				}
				value = value[end:]
			}
		}
	}
	add("authorization", r.Header.Values("Authorization"))
	add("x-goog-api-key", r.Header.Values("X-Goog-Api-Key"))
	add("x-api-key", r.Header.Values("X-Api-Key"))
	if r.URL != nil {
		query := r.URL.Query()
		add("query-key", query["key"])
		add("query-auth-token", query["auth_token"])
	}
	return keys
}

type childAccess struct{ budgets *Budgets }

func (b *Budgets) ChildAccess() sdkaccess.Provider { return childAccess{b} }

func (childAccess) Identifier() string { return "child-keys" }

func (a childAccess) Authenticate(_ context.Context, r *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	keys := childKeysIn(r)
	if len(keys) == 0 {
		return nil, sdkaccess.NewNotHandledError()
	}
	if len(keys) > 1 {
		return nil, childRefused(auth.NewChildKeyUnknown())
	}
	child, parentKey, state, err := a.budgets.findChild(sha256.Sum256([]byte(keys[0].key)))
	switch {
	case err != nil:
		return nil, &sdkaccess.AuthError{
			Code: sdkaccess.AuthErrorCodeInternal, Message: "The gateway can't check this key yet", StatusCode: http.StatusServiceUnavailable, Cause: err,
		}
	case state == ChildEnded:
		return nil, childRefused(auth.NewChildKeyEnded())
	case state != ChildKnown:
		return nil, childRefused(auth.NewChildKeyUnknown())
	}
	return &sdkaccess.Result{
		Provider:  sdkaccess.DefaultAccessProviderName,
		Principal: parentKey,
		Metadata:  map[string]string{"source": keys[0].source, ChildKeyMetadata: child.ID},
	}, nil
}

func childRefused(denied *auth.ChildKeyDenied) *sdkaccess.AuthError {
	return &sdkaccess.AuthError{
		Code: sdkaccess.AuthErrorCodeInvalidCredential, Message: denied.Error(), StatusCode: denied.StatusCode(), Cause: denied,
	}
}

func (b *Budgets) SetClientKeys(keys []string) {
	if b == nil {
		return
	}
	trimmed := make([]string, 0, len(keys))
	for _, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			trimmed = append(trimmed, key)
		}
	}
	b.clientKeys.Store(&trimmed)
}

func (b *Budgets) findChild(keySHA256 [sha256.Size]byte) (child Child, parentKey string, state ChildState, err error) {
	if b == nil || b.state.Load() == nil {
		return Child{}, "", ChildUnknown, nil
	}
	names := b.names.Load()
	if b.children.hasParents() && names == nil || !b.children.canTell() {
		return Child{}, "", ChildUnknown, ErrChildKeysNotLoaded
	}
	child, state = b.children.Find(keySHA256, b.now())
	if state == ChildUnknown {
		return Child{}, "", ChildUnknown, nil
	}
	if keys := b.clientKeys.Load(); keys != nil {
		for _, key := range *keys {
			if names.Of(key) == child.Parent {
				return child, key, state, nil
			}
		}
	}
	return Child{}, "", ChildUnknown, nil
}

func (b *Budgets) parentOf(principal string) (name string, current *state, refusal *APIError) {
	if b != nil {
		if current = b.state.Load(); current != nil {
			names := b.names.Load()
			if names == nil && b.children.hasParents() {
				return "", nil, refuse(CodeNotReady, "The names of the keys can't be read yet.")
			}
			name = names.Of(principal)
			if current.keys[name].MayHaveChildren {
				return name, current, nil
			}
		}
	}
	return "", nil, refuse(CodeNoChildKeys, "This key may not have child keys.")
}

func (b *Budgets) PutChildKey(ctx context.Context, principal string, child Child, keySHA256 [sha256.Size]byte) (ChildKeyAnswer, *APIError) {
	parent, _, refusal := b.parentOf(principal)
	if refusal != nil {
		return ChildKeyAnswer{}, refusal
	}
	now := b.now()
	child.Parent, child.Label = parent, hideKeys(child.Label, b.clientKeys.Load())
	evenIfTheCallerHangsUp, cancel := context.WithTimeout(context.WithoutCancel(ctx), savingTimeout)
	defer cancel()
	if err := b.children.Load(evenIfTheCallerHangsUp, now); err != nil {
		b.report(ProblemChildKeysNotLoaded, childKeysNotLoaded, err, now)
		return ChildKeyAnswer{}, refuse(CodeNotReady, "The child keys can't be read yet.")
	}
	used, err := b.children.Put(child, keySHA256, now)
	if err == nil {
		err = b.children.SaveNow(evenIfTheCallerHangsUp, child.ID, now)
	}
	switch {
	case errors.Is(err, ErrChildOfAnotherKey):
		return ChildKeyAnswer{}, refuse(CodeNoSuchChildKey, "This key has no child key with that id.")
	case errors.Is(err, ErrChildKeyTaken):
		return ChildKeyAnswer{}, refuse(CodeIDReused, "The id belongs to another key, or the key to another id.")
	case err != nil:
		b.report(ProblemChildKeysNotSaved, childKeysNotSaved, err, now)
		return ChildKeyAnswer{}, refuse(CodeNotReady, "The child key can't be stored now. Send it again.")
	}
	return ChildKeyAnswer{ID: child.ID, UsedUSD: used}, nil
}

func hideKeys(text string, clientKeys *[]string) string {
	if clientKeys != nil {
		text = hashedClientKeys(*clientKeys).hideIn(text)
	}
	return keyLike.ReplaceAllString(util.HideChildKeys(text), hiddenKey)
}

func (b *Budgets) ChildKeys(ctx context.Context, principal, cursor string) (ChildKeysAnswer, *APIError) {
	parent, current, refusal := b.parentOf(principal)
	if refusal != nil {
		return ChildKeysAnswer{}, refusal
	}
	now := b.now()
	keys, next, err := b.children.ChangedSince(cursor, parent, now)
	if err != nil {
		return ChildKeysAnswer{}, refuse(CodeNotReady, "The child keys can't be read yet.")
	}
	b.waitForTheWholeDay(ctx, now)
	today := usageOf(b.ledger.ByKey(current.midnight(now), now)[parent])
	return ChildKeysAnswer{Now: now.UTC(), Next: next, Parent: ChildKeysParent{UsedUSDToday: today.USD}, Keys: keys}, nil
}

func (b *Budgets) waitForTheWholeDay(ctx context.Context, now time.Time) {
	if b.dayIsWhole.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, childKeysLoadTimeout)
	defer cancel()
	b.dayIsWhole.Store(b.ledger.Load(ctx, now) == nil)
}

func (b *Budgets) loadChildKeys(ctx context.Context) {
	if !b.children.inUse() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, childKeysLoadTimeout)
	defer cancel()
	now := b.now()
	b.report(ProblemChildKeysNotLoaded, childKeysNotLoaded, b.children.Load(ctx, now), now)
}

func (b *Budgets) flushChildKeys(ctx context.Context, now time.Time) {
	if !b.children.inUse() {
		b.problems.clear(ProblemChildKeysNotLoaded)
		return
	}
	stopping := ctx
	ctx, cancel := context.WithTimeout(ctx, savingTimeout)
	defer cancel()
	errLoad := b.children.Load(ctx, now)
	if stopping.Err() != nil {
		return
	}
	b.report(ProblemChildKeysNotLoaded, childKeysNotLoaded, errLoad, now)
	if errLoad == nil {
		b.report(ProblemChildKeysNotSaved, childKeysNotSaved, b.children.Flush(ctx, now), now)
	}
}
