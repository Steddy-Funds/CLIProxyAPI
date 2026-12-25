package auth

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

type ChildBudget interface {
	AdmitChild(ctx context.Context, childID, parent string, providers []string, now time.Time) (end func(), denied *ChildKeyDenied)
}

type childBudgetHolder struct{ budget ChildBudget }

func (m *Manager) SetChildBudget(budget ChildBudget) {
	if budget == nil {
		m.childBudget.Store(nil)
		return
	}
	m.childBudget.Store(&childBudgetHolder{budget})
}

type ChildCall struct {
	id       string
	steers   bool
	accepted bool
	reports  openReports

	mu     sync.Mutex
	asked  bool
	denied *ChildKeyDenied
	end    func()
	ended  bool
}

type childCallContextKey struct{}

func WithChildCall(ctx context.Context, childID string) (context.Context, *ChildCall) {
	call := &ChildCall{id: childID}
	return context.WithValue(ctx, childCallContextKey{}, call), call
}

func WithChildCallOf(ctx, request context.Context) context.Context {
	if call := childCallFrom(request); call != nil {
		return context.WithValue(ctx, childCallContextKey{}, call)
	}
	return ctx
}

func ChildFromContext(ctx context.Context) (childID string) {
	if call := childCallFrom(ctx); call != nil {
		return call.id
	}
	return ""
}

func childCallFrom(ctx context.Context) *ChildCall {
	if ctx == nil {
		return nil
	}
	call, _ := ctx.Value(childCallContextKey{}).(*ChildCall)
	return call
}

func EndChildCall(ctx context.Context) { childCallFrom(ctx).End() }

func (c *ChildCall) End() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	c.release()
}

func (c *ChildCall) release() {
	if c.end != nil {
		c.end()
		c.end = nil
	}
}

func (c *ChildCall) admitOnce(ctx context.Context, budget ChildBudget, providers []string) *ChildKeyDenied {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.asked {
		c.asked = true
		c.end, c.denied = askChildBudget(ctx, budget, c.id, providers)
		if c.ended {
			c.release()
		}
	}
	return c.denied
}

func askChildBudget(ctx context.Context, budget ChildBudget, childID string, providers []string) (end func(), denied *ChildKeyDenied) {
	defer func() {
		if panicked := recover(); panicked != nil {
			log.WithField("panic", fmt.Sprintf("%T", panicked)).Error("key budgets: a child key's admission failed, so the request is served")
			end, denied = nil, nil
		}
	}()
	return budget.AdmitChild(ctx, childID, BudgetKeyFromContext(ctx), providers, time.Now())
}

func (m *Manager) admitChild(ctx context.Context, providers []string) error {
	call, holder := childCallFrom(ctx), m.childBudget.Load()
	if call == nil || holder == nil {
		return nil
	}
	if denied := call.admitOnce(ctx, holder.budget, canonicalProviders(providers)); denied != nil {
		return denied
	}
	return nil
}

func (m *Manager) AdmitChildsNextCall(ctx context.Context, provider string) (next context.Context, err error) {
	next, _ = WithChildCall(ctx, ChildFromContext(ctx))
	return next, m.admitChild(next, []string{provider})
}

func canonicalProviders(providers []string) []string {
	canonical := make([]string, 0, len(providers))
	for _, provider := range providers {
		if provider = canonicalSchedulingProvider(provider); provider != "" && !slices.Contains(canonical, provider) {
			canonical = append(canonical, provider)
		}
	}
	return canonical
}
