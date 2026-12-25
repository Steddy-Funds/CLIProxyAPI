package keybudget

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"go.etcd.io/bbolt"
)

func madeUpChildKey(digit string) string { return ChildKeyPrefix + strings.Repeat(digit, 32) }

func hashOfKey(key string) [sha256.Size]byte { return sha256.Sum256([]byte(key)) }

type childBench struct {
	*Budgets
	t      *testing.T
	client *flakyClient
	names  string
	now    time.Time
}

func (b *childBench) boot() {
	b.t.Helper()
	b.Budgets = b.withoutItsFlusher(NewKV(func() (kvstore.KVClient, bool, error) { return b.client, b.client != nil, nil }))
	b.Budgets.SetClientKeys([]string{"k-other", " k-agents ", "k-long"})
	b.Budgets.Apply(b.block("agents", "long"))
}

func (b *childBench) withoutItsFlusher(store *KV) *Budgets {
	budgets := newBudgets(Deps{}, store, func() time.Time { return b.now })
	budgets.stop, budgets.done = func() {}, make(chan struct{})
	close(budgets.done)
	return budgets
}

func (b *childBench) block(parents ...string) *config.KeyBudgetsConfig {
	block := testBlock(b.names)
	for _, name := range []string{"agents", "long"} {
		block.Keys = append(block.Keys, config.KeyBudgetKey{Name: name, Mode: config.KeyBudgetModeFree, MayHaveChildren: slices.Contains(parents, name)})
	}
	return block
}

func newChildBench(t *testing.T) *childBench {
	t.Helper()
	b := &childBench{t: t, client: openStore(t), names: filepath.Join(t.TempDir(), "names.json"), now: testNow}
	writeNames(t, b.names, map[string]string{"k-agents": "agents", "k-long": "long", "k-other": "product"})
	b.boot()
	return b
}

func (b *childBench) mustPut(id, digit string, capUSD *float64) ChildKeyAnswer {
	b.t.Helper()
	answer, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: id, Label: "thread " + id, CapUSD: capUSD, ExpiresAt: b.now.Add(24 * time.Hour)}, hashOfKey(madeUpChildKey(digit)))
	if refusal != nil {
		b.t.Fatalf("%+v", refusal)
	}
	return answer
}

func (b *childBench) used(childID string, tokens int64) {
	ctx, _ := auth.WithChildCall(auth.WithBudgetKey(context.Background(), "agents"), childID)
	b.HandleUsage(ctx, usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: usage.Detail{InputTokens: tokens}})
}

func (b *childBench) list(cursor string) (ids []string, answer ChildKeysAnswer) {
	b.t.Helper()
	answer, refusal := b.ChildKeys(context.Background(), "k-agents", cursor)
	if refusal != nil {
		b.t.Fatalf("%+v", refusal)
	}
	for _, key := range answer.Keys {
		ids = append(ids, key.ID)
	}
	return ids, answer
}

func (b *childBench) ask(key string) (*sdkaccess.Result, *sdkaccess.AuthError) {
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	request.Header.Set("X-Api-Key", key)
	return b.ChildAccess().Authenticate(context.Background(), request)
}

func refusalCode(refused *sdkaccess.AuthError) string {
	if denied, ok := errors.AsType[*auth.ChildKeyDenied](refused); ok {
		return denied.ErrorCode()
	}
	return ""
}

func TestAChildKeyInAnyPlaceDecidesTheCall(t *testing.T) {
	b := newChildBench(t)
	known, ended, unknown := madeUpChildKey("1"), madeUpChildKey("2"), madeUpChildKey("3")
	b.mustPut("known", "1", nil)
	b.mustPut("ended", "2", nil)
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "ended", ExpiresAt: b.now.Add(time.Hour), Ended: true}, hashOfKey(ended)); refusal != nil {
		t.Fatal(refusal)
	}
	places := map[string]func(r *http.Request, key string){
		"authorization": func(r *http.Request, key string) { r.Header.Add("Authorization", "Bearer "+key) },
		"raw":           func(r *http.Request, key string) { r.Header.Add("Authorization", key) },
		"x-goog":        func(r *http.Request, key string) { r.Header.Add("X-Goog-Api-Key", key) },
		"x-api-key":     func(r *http.Request, key string) { r.Header.Add("X-Api-Key", key) },
		"key":           func(r *http.Request, key string) { r.URL.RawQuery += "&key=" + url.QueryEscape(key) },
		"auth_token":    func(r *http.Request, key string) { r.URL.RawQuery += "&auth_token=" + url.QueryEscape(key) },
	}
	for key, want := range map[string]string{known: "", ended: "child_key_ended", unknown: "child_key_unknown", ChildKeyPrefix: "child_key_unknown", known + "0": "child_key_unknown"} {
		for ofChild, putChild := range places {
			for ofParent, putParent := range places {
				for _, childFirst := range []bool{true, false} {
					request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
					if childFirst {
						putChild(request, key)
						putParent(request, "k-long")
					} else {
						putParent(request, "k-long")
						putChild(request, key)
					}
					result, refused := b.ChildAccess().Authenticate(context.Background(), request)
					if want != "" {
						if result != nil || refusalCode(refused) != want || refused.HTTPStatusCode() != http.StatusUnauthorized || strings.Contains(refused.Error(), key) {
							t.Errorf("child in %s, parent in %s, child first %v: %+v %v, want %s", ofChild, ofParent, childFirst, result, refused, want)
						}
						continue
					}
					if refused != nil || result.Principal != "k-agents" || result.Provider != sdkaccess.DefaultAccessProviderName || result.Metadata[ChildKeyMetadata] != "known" {
						t.Errorf("child in %s, parent in %s, child first %v: %+v %v", ofChild, ofParent, childFirst, result, refused)
					}
				}
			}
		}
	}
}

func TestTwoChildKeysInOneRequestAreRefused(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.mustPut("b", "2", nil)
	for name, test := range map[string]struct {
		first, second, code string
	}{
		"the same key twice": {madeUpChildKey("1"), madeUpChildKey("1"), ""},
		"two known":          {madeUpChildKey("1"), madeUpChildKey("2"), "child_key_unknown"},
		"one of them unknown": {
			madeUpChildKey("1"), madeUpChildKey("3"), "child_key_unknown",
		},
	} {
		for _, oneHeader := range []bool{true, false} {
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			if oneHeader {
				request.Header.Set("Authorization", "Bearer "+test.first+", Bearer "+test.second)
			} else {
				request.Header.Set("Authorization", "Bearer "+test.first)
				request.Header.Set("X-Api-Key", test.second)
			}
			if _, refused := b.ChildAccess().Authenticate(context.Background(), request); refusalCode(refused) != test.code {
				t.Errorf("%s, one header %v: %v", name, oneHeader, refused)
			}
		}
	}
}

func TestOtherKeysAreLeftToTheOtherProviders(t *testing.T) {
	b := newChildBench(t)
	for _, key := range []string{"", "k-agents", "sk-made-up", "t3c-1"} {
		if _, refused := b.ask(key); !sdkaccess.IsAuthErrorCode(refused, sdkaccess.AuthErrorCodeNotHandled) {
			t.Errorf("%q: %v", key, refused)
		}
	}
}

func TestAChildIsUnknownWithoutAParentThatMayHaveIt(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	answers := func(when, want string) {
		t.Helper()
		result, refused := b.ask(madeUpChildKey("1"))
		if refusalCode(refused) != want || (want == "") != (result != nil) {
			t.Errorf("%s: %+v %v, want %q", when, result, refused, want)
		}
	}
	answers("as set up", "")
	b.Apply(b.block("long"))
	answers("its parent may no longer have children", "child_key_unknown")
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "a", ExpiresAt: b.now}, hashOfKey(madeUpChildKey("1"))); refusal == nil || refusal.Code != CodeNoChildKeys {
		t.Errorf("a put: %+v", refusal)
	}
	if _, refusal := b.ChildKeys(context.Background(), "k-agents", ""); refusal == nil || refusal.Code != CodeNoChildKeys {
		t.Errorf("a list: %+v", refusal)
	}
	b.Apply(b.block("agents"))
	answers("it may again", "")
	b.SetClientKeys([]string{"k-long"})
	answers("its parent's key is no client key any more", "child_key_unknown")
	b.SetClientKeys([]string{"k-agents"})
	b.Apply(nil)
	answers("there is no block", "child_key_unknown")
	if _, refusal := b.ChildKeys(context.Background(), "k-agents", ""); refusal == nil || refusal.Code != CodeNoChildKeys {
		t.Errorf("a list without a block: %+v", refusal)
	}
	b.boot()
	b.client.getErr = func(string) error { return errors.New("not now") }
	withoutParents := b.withoutItsFlusher(storeOn(b.client))
	withoutParents.Apply(b.block())
	b.Budgets = withoutParents
	answers("no key may have children, so none is waited for", "child_key_unknown")
	b.client.getErr = nil
	var none *Budgets
	if _, refused := none.ChildAccess().Authenticate(context.Background(), &http.Request{Header: http.Header{"X-Api-Key": {madeUpChildKey("1")}}}); refusalCode(refused) != "child_key_unknown" {
		t.Errorf("without budgets: %v", refused)
	}
}

func TestAChildsUseIsCountedBesideItsParents(t *testing.T) {
	b, without := newChildBench(t), newChildBench(t)
	b.mustPut("a", "1", nil)
	b.mustPut("b", "2", nil)
	for _, child := range []string{"a", "a", "b", ""} {
		b.used(child, 1_000_000)
		without.used("", 1_000_000)
	}
	parent := func(bench *childBench) Spend { return bench.ledger.Sum(Filter{Key: "agents"}, testNow) }
	if with := parent(b); with != parent(without) || with.Calls != 4 {
		t.Errorf("the parent has %+v with children and %+v without", with, parent(without))
	}
	_, answer := b.list("")
	if a, b := answer.Keys[0], answer.Keys[1]; !closeTo(a.UsedUSD, 8) || a.Calls != 2 || a.Tokens.Input != 2_000_000 || !closeTo(b.UsedUSD, 4) || b.Calls != 1 {
		t.Errorf("children: %+v", answer.Keys)
	}
	if !closeTo(answer.Parent.UsedUSDToday, 16) {
		t.Errorf("the parent's day: %v", answer.Parent.UsedUSDToday)
	}
}

func TestAnUnpricedModelIsNamedOnTheChild(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	for _, model := range []string{"zz-made-up", "aa-made-up", "zz-made-up", "claude-opus-5-5"} {
		ctx, _ := auth.WithChildCall(context.Background(), "a")
		b.HandleUsage(ctx, usage.Record{Provider: "claude", Model: model, Detail: usage.Detail{InputTokens: 10}})
	}
	if _, answer := b.list(""); !slices.Equal(answer.Keys[0].UnpricedModels, []string{"aa-made-up", "zz-made-up"}) {
		t.Errorf("%v", answer.Keys[0].UnpricedModels)
	}
}

func TestTheCursorGivesWhatChangedSinceIt(t *testing.T) {
	b := newChildBench(t)
	step := func(what, cursor string, want ...string) string {
		t.Helper()
		ids, answer := b.list(cursor)
		if !slices.Equal(ids, want) || answer.Next == "" {
			t.Errorf("%s: %v next %q, want %v", what, ids, answer.Next, want)
		}
		return answer.Next
	}
	empty := step("before the first", "")
	b.mustPut("a", "1", nil)
	b.mustPut("b", "2", nil)
	both := step("both are new", empty, "a", "b")
	step("nothing since", both)
	b.used("b", 10)
	one := step("one was used", both, "b")
	b.children.Refused("a", b.now)
	step("one was refused", one, "a")
	step("the older cursor still works", both, "a", "b")
	step("none", "", "a", "b")
	step("not a cursor", "x-1", "a", "b")
	step("a number of the future", one+"000", "a", "b")
	if _, refusal := b.PutChildKey(context.Background(), "k-long", Child{ID: "of-long", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("3"))); refusal != nil {
		t.Fatal(refusal)
	}
	_, ofAnother := b.list("")
	if other, _ := b.ChildKeys(context.Background(), "k-long", ofAnother.Next); len(other.Keys) != 1 || other.Keys[0].ID != "of-long" {
		t.Errorf("another parent sees %+v", other.Keys)
	}
	b.now = b.now.Add(25 * time.Hour)
	step("expired ones aren't in a full list", "")
	step("a change of an expired one is told", one, "a")
	b.flush(context.Background())
	b.now = testNow
	b.boot()
	step("a cursor from before the restart", one, "a", "b")
}

func TestChildKeysOutliveARestart(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", new(2.5))
	b.used("a", 1_000_000)
	ctx, _ := auth.WithChildCall(context.Background(), "a")
	b.HandleUsage(ctx, usage.Record{Provider: "claude", Model: "made-up", Detail: usage.Detail{InputTokens: 10}})
	b.children.Refused("a", b.now)
	_, before := b.list("")
	b.Shutdown(context.Background())
	b.now = b.now.Add(time.Minute)
	b.boot()
	_, after := b.list("")
	if first, second := before.Keys[0], after.Keys[0]; len(after.Keys) != 1 || second.UsedUSD != first.UsedUSD || second.Calls != 2 || !slices.Equal(second.UnpricedModels, []string{"made-up"}) || second.Refused != 1 ||
		*second.CapUSD != 2.5 || !second.CountingSince.Equal(first.CountingSince) || second.Tokens != first.Tokens || second.Label != first.Label || !second.ExpiresAt.Equal(first.ExpiresAt) {
		t.Errorf("before %+v, after %+v", first, second)
	}
	if after.Parent != before.Parent {
		t.Errorf("the parent's day went from %v to %v", before.Parent, after.Parent)
	}
	if _, refused := b.ask(madeUpChildKey("1")); refused != nil {
		t.Errorf("%v", refused)
	}
}

func TestAPutIsOnDiskWhenItIsAnswered(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", new(2.5))
	if b.client.synced == 0 {
		t.Error("the store wasn't synced")
	}
	b.boot()
	if _, refused := b.ask(madeUpChildKey("1")); refused != nil {
		t.Errorf("after a kill: %v", refused)
	}
	b.client.setErr = errors.New("disk full")
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "a", ExpiresAt: b.now.Add(time.Hour), Ended: true}, hashOfKey(madeUpChildKey("1"))); refusal == nil || refusal.Code != CodeNotReady {
		t.Fatalf("a put that can't be written: %+v", refusal)
	}
	if _, refused := b.ask(madeUpChildKey("1")); refusalCode(refused) != "child_key_ended" || !strings.Contains(problemCodes(b.Budgets), ProblemChildKeysNotSaved) {
		t.Errorf("%v, problems %s", refused, problemCodes(b.Budgets))
	}
	b.client.setErr = nil
	b.flush(context.Background())
	if codes := problemCodes(b.Budgets); codes != "" {
		t.Errorf("problems once it is written: %s", codes)
	}
	b.boot()
	if _, refused := b.ask(madeUpChildKey("1")); refusalCode(refused) != "child_key_ended" {
		t.Errorf("the next flush wrote %v", refused)
	}
}

func TestWhileTheStoreCantBeReadAChildIsNeitherKnownNorUnknown(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.used("a", 1_000_000)
	b.Shutdown(context.Background())
	for _, unreadable := range []string{childIndexKey, childStoreKey("a")} {
		b.client.getErr = func(key string) error {
			if key == storePrefix+unreadable {
				return errors.New("not now")
			}
			return nil
		}
		b.boot()
		if _, refused := b.ask(madeUpChildKey("1")); refused.HTTPStatusCode() != http.StatusServiceUnavailable || refusalCode(refused) != "" {
			t.Errorf("%s: %v", unreadable, refused)
		}
		if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "a", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("1"))); refusal == nil || refusal.Code != CodeNotReady {
			t.Errorf("%s: a put %+v", unreadable, refusal)
		}
		if _, refusal := b.ChildKeys(context.Background(), "k-agents", ""); refusal == nil || refusal.Code != CodeNotReady {
			t.Errorf("%s: a list %+v", unreadable, refusal)
		}
		if codes := problemCodes(b.Budgets); !strings.Contains(codes, ProblemChildKeysNotLoaded) {
			t.Errorf("%s: problems %q", unreadable, codes)
		}
		b.client.getErr = nil
		b.flush(context.Background())
		if _, answer := b.list(""); len(answer.Keys) != 1 || !closeTo(answer.Keys[0].UsedUSD, 4) || problemCodes(b.Budgets) != "" {
			t.Errorf("%s: once it can be read %+v, problems %q", unreadable, answer.Keys, problemCodes(b.Budgets))
		}
	}
}

func TestWithoutTheNamesAChildIsNeitherKnownNorUnknown(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.names += ".missing"
	b.boot()
	if _, refused := b.ask(madeUpChildKey("1")); refused.HTTPStatusCode() != http.StatusServiceUnavailable || refusalCode(refused) != "" {
		t.Errorf("%v", refused)
	}
}

func TestWithoutTheNamesTheEndpointsAskToWaitOnlyWhereChildrenMayBe(t *testing.T) {
	b := newChildBench(t)
	b.names += ".missing"
	for code, parents := range map[string][]string{CodeNotReady: {"agents"}, CodeNoChildKeys: nil} {
		b.boot()
		b.Apply(b.block(parents...))
		_, put := b.PutChildKey(context.Background(), "k-agents", Child{ID: "a", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("1")))
		_, list := b.ChildKeys(context.Background(), "k-agents", "")
		if put == nil || put.Code != code || list == nil || list.Code != code {
			t.Errorf("with %v: PUT %+v, GET %+v, want %s", parents, put, list, code)
		}
	}
	b.boot()
	b.Apply(b.block())
	if _, refused := b.ask(madeUpChildKey("1")); refusalCode(refused) != "child_key_unknown" {
		t.Errorf("no key may have children: %v", refused)
	}
}

func TestTheBlockCanGoWhileTheChildrenAreListed(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.boot()
	went := false
	b.client.getErr = func(string) error {
		went = true
		b.state.Store(nil)
		return nil
	}
	if ids, _ := b.list(""); !went || !slices.Equal(ids, []string{"a"}) {
		t.Errorf("the block went: %v, %v", went, ids)
	}
}

func TestAPutWithAnExpiryLongPastKeepsTheChildsUse(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.used("a", 1_000_000)
	_, before := b.list("")
	long := Child{ID: "a", ExpiresAt: time.Unix(0, 0)}
	answer, refusal := b.PutChildKey(context.Background(), "k-agents", long, hashOfKey(madeUpChildKey("1")))
	if refusal != nil || answer.UsedUSD == 0 {
		t.Fatalf("%+v, %+v", answer, refusal)
	}
	b.used("a", 1_000_000)
	if _, changed := b.list(before.Next); len(changed.Keys) != 1 || changed.Keys[0].UsedUSD != 2*answer.UsedUSD {
		t.Errorf("a poller sees %+v", changed.Keys)
	}
	b.flush(context.Background())
	b.now = b.now.Add(keepFor - time.Minute)
	b.boot()
	if _, refused := b.ask(madeUpChildKey("1")); refusalCode(refused) != "child_key_ended" {
		t.Errorf("%v", refused)
	}
	if _, refusal = b.PutChildKey(context.Background(), "k-agents", long, hashOfKey(madeUpChildKey("2"))); refusal == nil || refusal.Code != CodeIDReused {
		t.Errorf("the id with another key: %+v", refusal)
	}
}

func TestAPutIsKeptWhenItsCallerHangsUpAndTriedAgainWhenTheSyncFails(t *testing.T) {
	b := newChildBench(t)
	hungUp, hangUp := context.WithCancel(context.Background())
	hangUp()
	if _, refusal := b.PutChildKey(hungUp, "k-agents", Child{ID: "a", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("1"))); refusal != nil || problemCodes(b.Budgets) != "" || !b.client.bounded {
		t.Errorf("%+v, problems %q, with a time limit: %v", refusal, problemCodes(b.Budgets), b.client.bounded)
	}
	b.client.syncErr = errors.New("disk trouble")
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "b", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("2"))); refusal == nil || refusal.Code != CodeNotReady {
		t.Errorf("%+v", refusal)
	}
	tried := b.client.synced
	b.flush(context.Background())
	if b.client.synced != tried+1 || problemCodes(b.Budgets) != ProblemChildKeysNotSaved {
		t.Errorf("while the disk still fails: synced %d times more, problems %q", b.client.synced-tried, problemCodes(b.Budgets))
	}
	b.client.syncErr, b.client.sets = nil, nil
	b.flush(context.Background())
	wrote := slices.Clone(b.client.sets)
	b.flush(context.Background())
	if b.client.synced != tried+2 {
		t.Errorf("synced %d times more, want 2", b.client.synced-tried)
	}
	if !slices.Contains(wrote, storePrefix+childStoreKey("b")) || !slices.Contains(wrote, storePrefix+childIndexKey) || problemCodes(b.Budgets) != "" {
		t.Errorf("wrote %v, problems %q", wrote, problemCodes(b.Budgets))
	}
}

func TestTheListWithoutTheLastChildIsTriedAgain(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.Apply(b.block())
	b.now = b.now.Add(24*time.Hour + keepFor)
	b.client.setErr = errors.New("disk full")
	b.flush(context.Background())
	if !strings.Contains(problemCodes(b.Budgets), ProblemChildKeysNotSaved) {
		t.Errorf("problems %q", problemCodes(b.Budgets))
	}
	b.client.setErr, b.client.sets = nil, nil
	b.flush(context.Background())
	if !slices.Contains(b.client.sets, storePrefix+childIndexKey) || problemCodes(b.Budgets) != "" {
		t.Errorf("wrote %v, problems %q", b.client.sets, problemCodes(b.Budgets))
	}
}

func TestAStoreSwappedBeforeTheFirstWriteGetsEveryChild(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.boot()
	b.client = openStore(t)
	b.flush(context.Background())
	b.boot()
	if ids, _ := b.list(""); !slices.Equal(ids, []string{"a"}) {
		t.Errorf("%v", ids)
	}
}

func TestAChildSyncedToTheOldStoreOnlyIsSyncedToTheNewOne(t *testing.T) {
	b := newChildBench(t)
	b.client.syncErr = errors.New("disk trouble")
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "b", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("2"))); refusal == nil {
		t.Fatal("stored though the sync failed")
	}
	b.client = openStore(t)
	b.mustPut("a", "1", nil)
	tried := b.client.synced
	b.flush(context.Background())
	if !slices.Contains(b.client.sets, storePrefix+childStoreKey("b")) || b.client.synced != tried+1 {
		t.Errorf("wrote %v and synced %d times more", b.client.sets, b.client.synced-tried)
	}
	b.flush(context.Background())
	if b.client.synced != tried+1 {
		t.Error("synced again with nothing left to sync")
	}
}

func TestAChildAFlushWroteBeforeItsFailedSyncIsWrittenAgain(t *testing.T) {
	b := newChildBench(t)
	if _, err := b.children.Put(Child{ID: "a", Parent: "agents", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("1")), b.now); err != nil {
		t.Fatal(err)
	}
	b.flush(context.Background())
	b.client.syncErr = errors.New("disk trouble")
	if err := b.children.SaveNow(context.Background(), "a", b.now); err == nil {
		t.Fatal("saved though the sync failed")
	}
	b.client.syncErr, b.client.sets = nil, nil
	b.flush(context.Background())
	if !slices.Contains(b.client.sets, storePrefix+childStoreKey("a")) || !slices.Contains(b.client.sets, storePrefix+childIndexKey) {
		t.Errorf("wrote %v", b.client.sets)
	}
}

func TestAPutRightAfterTheStoreIsSwitchedOnKeepsTheChildsUse(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.used("a", 1_000_000)
	b.Shutdown(context.Background())
	store := b.client
	b.client = nil
	b.boot()
	b.client = store
	if _, refusal := b.PutChildKey(context.Background(), "k-long", Child{ID: "a", ExpiresAt: b.now.Add(time.Hour)}, hashOfKey(madeUpChildKey("1"))); refusal == nil || refusal.Code != CodeNoSuchChildKey {
		t.Errorf("another parent's put: %+v", refusal)
	}
	if answer := b.mustPut("a", "1", nil); !closeTo(answer.UsedUSD, 4) {
		t.Errorf("used %v, want 4", answer.UsedUSD)
	}
}

func TestChildKeysNobodyMayHaveAreNoProblem(t *testing.T) {
	b := newChildBench(t)
	b.client.getErr = func(key string) error {
		if key == storePrefix+childIndexKey {
			return errors.New("not now")
		}
		return nil
	}
	b.boot()
	if codes := problemCodes(b.Budgets); !strings.Contains(codes, ProblemChildKeysNotLoaded) {
		t.Errorf("problems %q", codes)
	}
	b.Apply(b.block())
	b.flush(context.Background())
	if codes := problemCodes(b.Budgets); codes != "" {
		t.Errorf("problems %q", codes)
	}
}

func TestAFlushOfTheChildKeysHasATimeLimit(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.used("a", 1_000_000)
	b.client.bounded = false
	b.flushChildKeys(context.Background(), b.now)
	if !b.client.bounded {
		t.Error("no time limit")
	}
}

func TestChildrenInMemoryAreForgottenToo(t *testing.T) {
	b := newChildBench(t)
	b.Budgets = b.withoutItsFlusher(storeOn(nil))
	b.SetClientKeys([]string{"k-agents"})
	b.Apply(b.block("agents"))
	b.mustPut("a", "1", nil)
	b.now = b.now.Add(24*time.Hour + keepFor)
	b.flush(context.Background())
	if left := len(b.children.byID) + len(b.children.idOf); left != 0 {
		t.Errorf("%d left", left)
	}
}

func (b *childBench) damage(key string, raw []byte) {
	b.t.Helper()
	store := b.client.KVClient.(*kvstore.BoltStore)
	path := store.Path()
	if err := store.Close(); err != nil {
		b.t.Fatal(err)
	}
	file, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	if err = errors.Join(file.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte("cpa_kv")).Put([]byte(storePrefix+key), raw)
	}), file.Close()); err != nil {
		b.t.Fatal(err)
	}
	reopened, err := kvstore.OpenBoltStore(path, kvstore.WithSyncMode("never"), kvstore.WithNowFunc(func() time.Time { return testNow }))
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = reopened.Close() })
	b.client = &flakyClient{KVClient: reopened}
}

func TestAnEntryTheStoreItselfCantReadCostsOnlyThatChild(t *testing.T) {
	for name, raw := range map[string][]byte{"cut short": {1}, "of another version": []byte("\x09\x00\x00\x00\x00\x00\x00\x00\x00{}")} {
		t.Run(name, func(t *testing.T) {
			b := newChildBench(t)
			b.mustPut("a", "1", nil)
			b.mustPut("b", "2", nil)
			b.used("b", 1_000_000)
			before := b.mustPut("b", "2", nil).UsedUSD
			b.Shutdown(context.Background())
			b.damage(childStoreKey("a"), raw)
			b.boot()
			if ids, answer := b.list(""); !slices.Equal(ids, []string{"b"}) || before == 0 || answer.Keys[0].UsedUSD != before {
				t.Errorf("%v, %+v, want %v used", ids, answer, before)
			}
			b.mustPut("a", "1", nil)
			b.boot()
			if ids, _ := b.list(""); !slices.Equal(ids, []string{"a", "b"}) {
				t.Errorf("after a new PUT: %v", ids)
			}
			b.Shutdown(context.Background())
			b.damage(childIndexKey, raw)
			b.boot()
			b.mustPut("a", "1", nil)
			b.boot()
			if ids, _ := b.list(""); !slices.Equal(ids, []string{"a"}) {
				t.Errorf("after a damaged list and a new PUT: %v", ids)
			}
		})
	}
}

func TestADamagedRecordCostsOnlyThatChild(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.mustPut("b", "2", nil)
	b.used("a", 1_000_000)
	b.Shutdown(context.Background())
	if _, err := b.client.KVSet(context.Background(), storePrefix+childStoreKey("a"), []byte("{"), kvstore.KVSetOptions{}); err != nil {
		t.Fatal(err)
	}
	b.now = b.now.Add(time.Minute)
	b.boot()
	if ids, _ := b.list(""); !slices.Equal(ids, []string{"b"}) {
		t.Errorf("%v", ids)
	}
	if answer := b.mustPut("a", "1", nil); answer.UsedUSD != 0 {
		t.Errorf("%+v", answer)
	}
	if _, answer := b.list(""); !answer.Keys[0].CountingSince.Equal(b.now) {
		t.Errorf("counting since %v", answer.Keys[0].CountingSince)
	}
}

func TestAnExpiredChildIsRememberedAndThenForgotten(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	expires := b.now.Add(24 * time.Hour)
	for _, step := range []struct {
		at   time.Time
		code string
	}{{expires, "child_key_ended"}, {expires.Add(keepFor - time.Second), "child_key_ended"}, {expires.Add(keepFor), "child_key_unknown"}} {
		b.now = step.at
		b.flush(context.Background())
		if _, refused := b.ask(madeUpChildKey("1")); refusalCode(refused) != step.code {
			t.Errorf("%v: %v", step.at, refused)
		}
	}
	b.boot()
	if len(b.children.byID) != 0 {
		t.Error("the forgotten child came back")
	}
}

func TestAChildThatNeverExpiresInOurTimeIsStored(t *testing.T) {
	b := newChildBench(t)
	far := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", Child{ID: "a", ExpiresAt: far}, hashOfKey(madeUpChildKey("1"))); refusal != nil {
		t.Fatal(refusal)
	}
	b.boot()
	if _, answer := b.list(""); len(answer.Keys) != 1 || !answer.Keys[0].ExpiresAt.Equal(far) {
		t.Errorf("%+v", answer.Keys)
	}
}

func TestAnotherStoreGetsEveryChild(t *testing.T) {
	b := newChildBench(t)
	b.mustPut("a", "1", nil)
	b.client = openStore(t)
	b.flush(context.Background())
	b.boot()
	if ids, _ := b.list(""); !slices.Equal(ids, []string{"a"}) {
		t.Errorf("%v", ids)
	}
}

func TestWithoutAStoreChildrenLiveInMemory(t *testing.T) {
	b := newChildBench(t)
	b.client = nil
	budgets := b.withoutItsFlusher(storeOn(nil))
	b.Budgets = budgets
	b.SetClientKeys([]string{"k-agents"})
	b.Apply(b.block("agents"))
	b.mustPut("a", "1", nil)
	if _, refused := b.ask(madeUpChildKey("1")); refused != nil {
		t.Error(refused)
	}
	b.flush(context.Background())
	if codes := problemCodes(budgets); strings.Contains(codes, "child") {
		t.Errorf("problems: %s", codes)
	}
}

func TestNoKeyIsStoredOrShownWithAChild(t *testing.T) {
	b := newChildBench(t)
	key := madeUpChildKey("1")
	child := Child{ID: "a", Label: "a thread " + key + " of k-agents with sk-made-up-0123456789", ExpiresAt: b.now.Add(time.Hour)}
	if _, refusal := b.PutChildKey(context.Background(), "k-agents", child, hashOfKey(key)); refusal != nil {
		t.Fatal(refusal)
	}
	b.flush(context.Background())
	if _, answer := b.list(""); answer.Keys[0].Label != "a thread [key] of [key] with [key]" {
		t.Errorf("label: %s", answer.Keys[0].Label)
	}
	for _, name := range b.client.sets {
		stored, _, err := b.client.KVGet(context.Background(), name)
		if text := name + string(stored); err != nil || strings.Contains(text, key) || strings.Contains(text, "k-agents") || strings.Contains(text, ChildKeyPrefix) {
			t.Errorf("%v: %s", err, text)
		}
	}
	var hidden *clientKeys
	if got := hidden.hideIn("x " + key + " y"); got != "x [key] y" {
		t.Errorf("hidden without client keys: %s", got)
	}
}
