package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// KeyBudget decides which logins a client key may use. It is asked once for a
// client request, however many attempts that takes.
type KeyBudget interface {
	// Admit answers for one client request. providers are all it may reach, every
	// step of its route included. Denied only when each of them refuses.
	Admit(key string, providers []string, now time.Time) (View, *BudgetDenied)
	// Release ends what Admit reserved. It may be called more than once.
	Release(View)
	HoldsInForce(provider string, now time.Time) bool
}

// View is what one admitted request may use. It is fixed: a later change never
// takes a login from a request that is running.
type View struct {
	// Withheld has the logins this key may not use now, by auth ID.
	Withheld map[string]*BudgetDenied

	lease *budgetLease
}

type budgetLease struct {
	once sync.Once
	end  func()
}

// NewView returns a view whose End calls end once. A nil end reserves nothing.
func NewView(withheld map[string]*BudgetDenied, end func()) View {
	if end == nil {
		return View{Withheld: withheld}
	}
	return View{Withheld: withheld, lease: &budgetLease{end: end}}
}

// End ends the view's reservation once, on whichever copy it is called and however
// often.
func (v View) End() {
	if v.lease != nil {
		v.lease.once.Do(v.lease.end)
	}
}

// Reasons of a BudgetDenied.
const (
	BudgetReasonPace  = "pace"
	BudgetReasonHold  = "hold"
	BudgetReasonSpare = "spare"
	BudgetReasonEmpty = "empty"
)

// BudgetDenied says that a key's budget refuses a request. No login is at fault.
type BudgetDenied struct {
	Key, Provider string
	Reason        string    // one of the BudgetReason constants
	RetryAt       time.Time // at least 60 s ahead
}

func (d *BudgetDenied) Error() string {
	return fmt.Sprintf("gateway budget: key %s is refused on %s (%s)", d.Key, d.Provider, d.Reason)
}

// StatusCode implements cliproxyexecutor.StatusError.
func (d *BudgetDenied) StatusCode() int { return http.StatusTooManyRequests }

// SetKeyBudget installs the budgets. Nil turns them off. Nothing asks them yet.
func (m *Manager) SetKeyBudget(KeyBudget) {}

type budgetKeyContextKey struct{}

// WithBudgetKey records the budget name of the request's client key. The name is
// settled once, when the call comes in, so that the ledger, the gate and a refusal
// agree on it. It is never the key itself.
func WithBudgetKey(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, budgetKeyContextKey{}, name)
}

// BudgetKeyFromContext returns the name WithBudgetKey recorded, or "".
func BudgetKeyFromContext(ctx context.Context) string {
	name, _ := ctx.Value(budgetKeyContextKey{}).(string)
	return name
}
