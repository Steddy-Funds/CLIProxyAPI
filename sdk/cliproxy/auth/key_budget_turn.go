package auth

import (
	"context"
	"errors"
	"sync"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

var errBoundLoginWithheld = errors.New("the budget keeps this connection's login for another key; reconnect to use another login")

type BudgetTurn struct {
	mu      sync.Mutex
	loginID string
	view    View
	closed  bool
}

type budgetTurnContextKey struct{}

func WithBudgetTurn(ctx context.Context) (context.Context, *BudgetTurn) {
	turn := &BudgetTurn{}
	context.AfterFunc(ctx, turn.close)
	return context.WithValue(ctx, budgetTurnContextKey{}, turn), turn
}

func (t *BudgetTurn) RunsOn(loginID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loginID = loginID
}

func (t *BudgetTurn) End() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.view.End()
}

func (t *BudgetTurn) close() {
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
	loginID, provider := m.loginOf(turn)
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
