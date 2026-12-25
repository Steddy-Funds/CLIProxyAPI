package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type askedChild struct {
	id, parent string
	providers  []string
}

type fakeChildBudget struct {
	mu            sync.Mutex
	spent, panics bool
	asked         []askedChild
	underWay      int
}

func (b *fakeChildBudget) AdmitChild(_ context.Context, childID, parent string, providers []string, _ time.Time) (func(), *ChildKeyDenied) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, askedChild{childID, parent, providers})
	if b.panics {
		panic("the cap is broken")
	}
	if b.spent {
		return nil, NewChildKeySpent(3, 2, false)
	}
	b.underWay++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.underWay--
	}, nil
}

func (b *fakeChildBudget) wantUnderWay(t *testing.T, when string, want int) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.underWay != want {
		t.Errorf("%s: %d calls under way, want %d", when, b.underWay, want)
	}
}

const childFallback = "gpt-6.3-astra"

func newChildTest(t *testing.T) (*modelRouteTest, *managerBudget, *fakeChildBudget) {
	t.Helper()
	r, parents := newBudgetTest(t, budgetModel, childFallback)
	r.login("next", "codex", childFallback)
	child := &fakeChildBudget{}
	r.manager.SetChildBudget(child)
	return r, parents, child
}

func childsWaysIn() map[string]func(*Manager, context.Context) error {
	request, opts := cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}
	return map[string]func(*Manager, context.Context) error{
		"execute": func(m *Manager, ctx context.Context) error {
			_, err := m.Execute(ctx, []string{"claude"}, request, opts)
			return err
		},
		"stream": func(m *Manager, ctx context.Context) error {
			return executeStreamToResult(ctx, m, request, cliproxyexecutor.Options{Stream: true})
		},
		"without a route": func(m *Manager, ctx context.Context) error {
			_, err := m.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: childFallback}, opts)
			return err
		},
		"SelectAuth": func(m *Manager, ctx context.Context) error {
			_, err := m.SelectAuth(ctx, "claude", budgetModel, opts)
			return err
		},
		"SelectAuthExcluding": func(m *Manager, ctx context.Context) error {
			_, err := m.SelectAuthExcluding(ctx, "claude", budgetModel, opts, map[string]struct{}{"elsewhere": {}})
			return err
		},
		"SelectAuthByKind": func(m *Manager, ctx context.Context) error {
			_, err := m.SelectAuthByKind(ctx, "claude", "", AuthKindOAuth, opts)
			return err
		},
		"a plugin's executor": func(m *Manager, ctx context.Context) error { return m.AdmitPluginExecutor(ctx, "some-plugin") },
	}
}

func TestASpentChildIsRefusedBeforeAnythingOfItsParentIsAsked(t *testing.T) {
	for name, call := range childsWaysIn() {
		for _, parentsBudget := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				r, parents, child := newChildTest(t)
				if !parentsBudget {
					r.manager.SetKeyBudget(nil)
				}
				child.spent = true
				before := r.logins()
				ctx, running := WithChildCall(WithBudgetKey(context.Background(), "swarm"), "child-1")
				err := call(r.manager, ctx)
				running.End()
				if denied, ok := errors.AsType[*ChildKeyDenied](err); !ok || denied.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("error %v", err)
				}
				r.wantCalls()
				if len(parents.asked) != 0 || !reflect.DeepEqual(before, r.logins()) {
					t.Errorf("the parent's budget was asked for %v, or a login changed", parents.asked)
				}
				if len(child.asked) != 1 || child.asked[0].id != "child-1" || child.asked[0].parent != "swarm" || len(child.asked[0].providers) == 0 {
					t.Errorf("the cap was asked for %v", child.asked)
				}
			})
		}
	}
}

func TestAChildsCallIsUnderWayFromItsAdmissionToItsEnd(t *testing.T) {
	for name, call := range childsWaysIn() {
		t.Run(name, func(t *testing.T) {
			r, _, child := newChildTest(t)
			ctx, running := WithChildCall(context.Background(), "child-1")
			for range 2 {
				if err := call(r.manager, ctx); err != nil {
					t.Fatal(err)
				}
				child.wantUnderWay(t, "before the request ends", 1)
			}
			if len(child.asked) != 1 {
				t.Errorf("one request asked %d times", len(child.asked))
			}
			running.End()
			running.End()
			child.wantUnderWay(t, "after it", 0)
		})
	}
}

func TestARequestThatEndedKeepsNothingUnderWay(t *testing.T) {
	r, _, child := newChildTest(t)
	ctx, running := WithChildCall(context.Background(), "child-1")
	running.End()
	if err := r.manager.AdmitPluginExecutor(ctx, "some-plugin"); err != nil {
		t.Fatal(err)
	}
	child.wantUnderWay(t, "a late admission", 0)
}

func TestACapThatPanicsServes(t *testing.T) {
	r, _, child := newChildTest(t)
	child.panics = true
	ctx, running := WithChildCall(context.Background(), "child-1")
	defer running.End()
	if err := childsWaysIn()["execute"](r.manager, ctx); err != nil {
		t.Fatal(err)
	}
}

func TestACallWithoutAChildKeyNeverAsksTheCap(t *testing.T) {
	r, _, child := newChildTest(t)
	child.spent = true
	for name, call := range childsWaysIn() {
		if err := call(r.manager, WithBudgetKey(context.Background(), "swarm")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(child.asked) != 0 {
		t.Errorf("asked for %v", child.asked)
	}
}

func TestTheNextTurnOfAnOpenConnectionIsACallOfItsOwn(t *testing.T) {
	r, parents, child := newChildTest(t)
	connection, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	first, _ := WithChildCall(connection, "child-1")
	first, turn := WithBudgetTurn(first)
	if _, err := r.manager.Execute(first, []string{"claude"}, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}); err != nil {
		t.Fatal(err)
	}
	turn.RunsOn("a")
	child.wantUnderWay(t, "during the first turn", 1)
	turn.End()
	child.wantUnderWay(t, "between turns", 0)

	next, _ := WithChildCall(first, "child-1")
	if err := r.manager.AdmitNextTurn(next, turn); err != nil {
		t.Fatal(err)
	}
	child.wantUnderWay(t, "during the second turn", 1)
	turn.End()

	parents.withhold("a", "b")
	withheld, _ := WithChildCall(first, "child-1")
	if err := r.manager.AdmitNextTurn(withheld, turn); err == nil {
		t.Fatal("the parent's refusal is gone")
	}
	child.wantUnderWay(t, "after the parent refused the turn", 0)
	parents.withhold()

	child.spent = true
	asked := len(parents.asked)
	for _, login := range []string{"a", "a login that is gone"} {
		turn.RunsOn(login)
		spent, _ := WithChildCall(first, "child-1")
		if denied, ok := errors.AsType[*ChildKeyDenied](r.manager.AdmitNextTurn(spent, turn)); !ok {
			t.Errorf("on %s the turn past the cap got %v", login, denied)
		}
	}
	if len(parents.asked) != asked {
		t.Errorf("the parent's budget was asked for a refused turn")
	}

	child.spent = false
	last, _ := WithChildCall(first, "child-1")
	if err := r.manager.AdmitNextTurn(last, turn); err != nil {
		t.Fatal(err)
	}
	turn.close()
	child.wantUnderWay(t, "after the connection closed", 0)

	late, _ := WithChildCall(first, "child-1")
	if err := r.manager.AdmitNextTurn(late, turn); err != nil {
		t.Fatal(err)
	}
	child.wantUnderWay(t, "a turn admitted while the connection closed", 0)
}

func TestWithoutAChildBudgetAChildIsServed(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetChildBudget(&fakeChildBudget{spent: true})
	ctx, _ := WithChildCall(t.Context(), "child-1")
	if _, err := manager.AdmitChildsNextCall(ctx, "codex"); err == nil {
		t.Error("a spent child is served")
	}
	manager.SetChildBudget(nil)
	if manager.childBudget.Load() != nil {
		t.Error("no budget is kept as one")
	}
	if _, err := manager.AdmitChildsNextCall(ctx, "codex"); err != nil {
		t.Error(err)
	}
}
