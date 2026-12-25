package auth

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

var (
	errBoundLoginWithheld = errors.New("the budget keeps this connection's login for another key; reconnect to use another login")
	errBoundToAFallback   = errors.New("this connection runs on a fallback model, which this key's calls don't get; reconnect to use the model asked for")
)

type BudgetTurn struct {
	mu      sync.Mutex
	loginID string
	view    View
	closed  bool
	calls   childTurns

	askedModel, servedModel string
}

type budgetTurnContextKey struct{}

func WithBudgetTurn(ctx context.Context) (context.Context, *BudgetTurn) {
	turn := &BudgetTurn{}
	if childID := ChildFromContext(ctx); childID != "" {
		var call *ChildCall
		ctx, call = WithChildCall(ctx, childID)
		turn.calls.admitted(call)
		ctx = cliproxyexecutor.WithWebsocketTurns(ctx, &turn.calls)
	}
	context.AfterFunc(ctx, turn.close)
	return context.WithValue(ctx, budgetTurnContextKey{}, turn), turn
}

func (t *BudgetTurn) RunsOn(loginID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loginID = loginID
}

func noteModelsOfTurn(ctx context.Context, asked, served string) {
	if turn, ok := ctx.Value(budgetTurnContextKey{}).(*BudgetTurn); ok {
		turn.mu.Lock()
		defer turn.mu.Unlock()
		turn.askedModel, turn.servedModel = asked, served
	}
}

func (m *Manager) runsOnAFallbackNotForItsKey(ctx context.Context, turn *BudgetTurn) bool {
	turn.mu.Lock()
	asked, served := turn.askedModel, turn.servedModel
	turn.mu.Unlock()
	_, provider := m.loginOf(turn)
	return provider != "" && m.isFallbackNotForItsKey(ctx, asked, modelRouteStep{served, provider})
}

func (m *Manager) LoginIsAFallbackNotForItsKey(ctx context.Context, model, loginID string) bool {
	if m == nil || m.HomeEnabled() {
		return false
	}
	m.mu.RLock()
	login := m.auths[loginID]
	provider := canonicalSchedulingProvider(executorKeyFromAuth(login))
	m.mu.RUnlock()
	return login != nil && m.isFallbackNotForItsKey(ctx, model, modelRouteStep{model, provider})
}

func (m *Manager) isFallbackNotForItsKey(ctx context.Context, asked string, served modelRouteStep) bool {
	route, _ := m.modelRoute(thinking.ParseSuffix(asked).ModelName)
	if !slices.Contains(route.ExceptKeys, BudgetKeyFromContext(ctx)) {
		return false
	}
	ofTheRoute := len(route.Providers) == 0 || slices.ContainsFunc(route.Providers, func(provider string) bool {
		return canonicalSchedulingProvider(provider) == served.provider
	})
	return !ofTheRoute || !sameCanonicalModelKey(served.model, asked)
}

func (t *BudgetTurn) End() {
	t.calls.endedOnTheWayToTheClient()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.view.End()
}

func (t *BudgetTurn) close() {
	t.calls.close()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.view.End()
}

func (t *BudgetTurn) current() View {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.view
}

func (t *BudgetTurn) reserve(view View) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if view.lease != t.view.lease {
		t.view.End()
	}
	t.view = view
	if t.closed {
		view.End()
	}
}

func (m *Manager) AdmitNextTurn(ctx context.Context, turn *BudgetTurn) error {
	if m == nil {
		return nil
	}
	child := childCallFrom(ctx)
	loginID, provider := m.loginOf(turn)
	if err := m.admitChild(ctx, []string{provider}); err != nil {
		return err
	}
	if err := m.admitParentsNextTurn(ctx, turn, loginID, provider); err != nil {
		child.End()
		return err
	}
	turn.calls.admitted(child)
	return nil
}

func (m *Manager) admitParentsNextTurn(ctx context.Context, turn *BudgetTurn, loginID, provider string) error {
	if m.runsOnAFallbackNotForItsKey(ctx, turn) {
		return errBoundToAFallback
	}
	if provider == "" {
		return nil
	}
	ctx, view, err := m.admitToBudget(ctx, []string{provider})
	if err != nil {
		return err
	}
	if view.deniedOn(loginID, provider) == nil {
		return nil
	}
	if denied := m.denialOfEveryLogin(ctx, []string{provider}, "", cliproxyexecutor.Options{}); denied != nil {
		view.finish(denied)
		return denied
	}
	view.End()
	return errBoundLoginWithheld
}

func (m *Manager) loginOf(turn *BudgetTurn) (loginID, provider string) {
	turn.mu.Lock()
	loginID = turn.loginID
	turn.mu.Unlock()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if login := m.auths[loginID]; login != nil {
		provider = canonicalSchedulingProvider(executorKeyFromAuth(login))
	}
	return loginID, provider
}
