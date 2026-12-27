package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type KeyBudget interface {
	Admit(key, askedModel string, reachableProviders []string, now time.Time) (View, *BudgetDenied)
	Release(View)
	HoldsInForce(provider string, now time.Time) bool
}

type View struct {
	Withheld         map[string]*BudgetDenied
	RefusedProviders map[string]*BudgetDenied

	lease        *budgetLease
	reportFailed func(err error, now time.Time)
}

type budgetLease struct {
	mu              sync.Mutex
	release, resume func()
	resting         bool
}

func NewView(withheldByAuthID map[string]*BudgetDenied, end func()) View {
	return NewReservedView(withheldByAuthID, end, nil)
}

func NewReservedView(withheldByAuthID map[string]*BudgetDenied, release, resume func()) View {
	view := View{Withheld: withheldByAuthID}
	if release != nil {
		view.lease = &budgetLease{release: release, resume: resume}
	}
	return view
}

func (v View) ReportingFailures(report func(err error, now time.Time)) View {
	v.reportFailed = report
	return v
}

func (v View) End() {
	lease := v.lease
	if lease == nil {
		return
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	release := lease.release
	lease.release = nil
	if release != nil && !lease.resting {
		release()
	}
}

func (l *budgetLease) rest() bool {
	if l == nil || l.resume == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.release == nil || l.resting {
		return false
	}
	l.resting = true
	l.release()
	return true
}

func (l *budgetLease) wake(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.release != nil && l.resting {
		l.resume()
		l.resting = false
	}
	return nil
}

func (v View) finish(err error) {
	v.End()
	v.ReportFailure(err, time.Now())
}

func (v View) ReportFailure(err error, now time.Time) {
	if err != nil && v.reportFailed != nil {
		v.reportFailed(err, now)
	}
}

func (v View) finishWithStream(ctx context.Context, result *cliproxyexecutor.StreamResult, err error) *cliproxyexecutor.StreamResult {
	if err != nil || result == nil || result.Chunks == nil || v.lease == nil {
		v.finish(err)
		return result
	}
	forwarded := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(forwarded)
		defer v.End()
		for {
			select {
			case <-ctx.Done():
				v.End()
				drainStream(result.Chunks)
				return
			case chunk, open := <-result.Chunks:
				if !open {
					return
				}
				select {
				case <-ctx.Done():
					v.End()
					drainStream(result.Chunks)
					return
				case forwarded <- chunk:
				}
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: result.Headers, Chunks: forwarded}
}

func drainStream(chunks <-chan cliproxyexecutor.StreamChunk) {
	for range chunks {
	}
}

func (v *View) denied(auth *Auth) *BudgetDenied {
	if v == nil || auth == nil {
		return nil
	}
	if len(v.RefusedProviders) == 0 {
		return v.Withheld[auth.ID]
	}
	return v.deniedOn(auth.ID, canonicalSchedulingProvider(executorKeyFromAuth(auth)))
}

func (v *View) deniedOn(loginID, provider string) *BudgetDenied {
	if denied := v.Withheld[loginID]; denied != nil {
		return denied
	}
	return v.RefusedProviders[provider]
}

const (
	BudgetReasonPace  = "pace"
	BudgetReasonHold  = "hold"
	BudgetReasonSpare = "spare"
	BudgetReasonEmpty = "empty"
)

type BudgetDenied struct {
	Key, Provider string
	Reason        string
	RetryAt       time.Time
}

func (d *BudgetDenied) Error() string {
	return fmt.Sprintf("gateway budget: key %s is refused on %s (%s)", d.Key, d.Provider, d.Reason)
}

func (d *BudgetDenied) StatusCode() int { return http.StatusTooManyRequests }

func (d *BudgetDenied) IsRequestStop() bool { return true }

func earliestBudgetDenial(a, b *BudgetDenied) *BudgetDenied {
	if a == nil || b != nil && b.RetryAt.Before(a.RetryAt) {
		return b
	}
	return a
}

type keyBudgetHolder struct{ budget KeyBudget }

func (m *Manager) SetKeyBudget(budget KeyBudget) {
	if budget == nil {
		m.keyBudget.Store(nil)
		return
	}
	m.keyBudget.Store(&keyBudgetHolder{budget})
}

func (m *Manager) activeKeyBudget() KeyBudget {
	holder := m.keyBudget.Load()
	if holder == nil || m.HomeEnabled() {
		return nil
	}
	return holder.budget
}

func (m *Manager) budgetHoldsInForce(provider string, now time.Time) bool {
	budget := m.activeKeyBudget()
	return budget != nil && budget.HoldsInForce(provider, now)
}

type budgetKeyContextKey struct{}
type budgetModelContextKey struct{}
type budgetViewContextKey struct{}
type budgetRequestContextKey struct{}

func WithBudgetKey(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, budgetKeyContextKey{}, name)
}

func BudgetKeyFromContext(ctx context.Context) string {
	name, _ := ctx.Value(budgetKeyContextKey{}).(string)
	return name
}

func WithBudgetModel(ctx context.Context, askedByTheClient string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, namedFurtherOut := BudgetModelFromContext(ctx); namedFurtherOut {
		return ctx
	}
	return context.WithValue(ctx, budgetModelContextKey{}, askedByTheClient)
}

func BudgetModelFromContext(ctx context.Context) (askedByTheClient string, named bool) {
	askedByTheClient, named = ctx.Value(budgetModelContextKey{}).(string)
	return askedByTheClient, named
}

type budgetRequest struct {
	mu        sync.Mutex
	admitted  bool
	providers []string
	view      View
	denied    *BudgetDenied
}

func WithSingleBudgetAdmission(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetRequestContextKey{}, &budgetRequest{})
}

func (r *budgetRequest) admittedFor(providers []string) bool {
	return r.admitted && !slices.ContainsFunc(providers, func(provider string) bool {
		return !slices.Contains(r.providers, provider)
	})
}

func budgetViewFromContext(ctx context.Context) *View {
	if ctx == nil {
		return nil
	}
	if view, ok := ctx.Value(budgetViewContextKey{}).(*View); ok {
		return view
	}
	if request, ok := ctx.Value(budgetRequestContextKey{}).(*budgetRequest); ok {
		request.mu.Lock()
		defer request.mu.Unlock()
		if request.admitted {
			return &request.view
		}
	}
	return nil
}

func (m *Manager) admitToBudget(ctx context.Context, providers []string) (context.Context, View, error) {
	if err := m.admitChild(ctx, providers); err != nil {
		return ctx, View{}, err
	}
	budget := m.activeKeyBudget()
	if budget == nil {
		return ctx, View{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	canonical := canonicalProviders(providers)
	var view View
	var denied *BudgetDenied
	if request, ok := ctx.Value(budgetRequestContextKey{}).(*budgetRequest); ok {
		view, denied = request.admitOnce(ctx, budget, canonical)
	} else {
		view, denied = askKeyBudget(ctx, budget, canonical)
	}
	if denied != nil {
		return ctx, View{}, denied
	}
	reserveForTheTurnOf(ctx, view)
	return context.WithValue(ctx, budgetViewContextKey{}, &view), view, nil
}

func (r *budgetRequest) admitOnce(ctx context.Context, budget KeyBudget, providers []string) (View, *BudgetDenied) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.admittedFor(providers) {
		return r.view, r.denied
	}
	view, denied := askKeyBudget(ctx, budget, providers)
	if !r.admitted {
		r.admitted, r.providers, r.view, r.denied = true, providers, view, denied
	}
	return view, denied
}

func askKeyBudget(ctx context.Context, budget KeyBudget, providers []string) (view View, denied *BudgetDenied) {
	defer func() {
		if panicked := recover(); panicked != nil {
			log.WithField("panic", fmt.Sprintf("%T", panicked)).Error("key budgets: admission failed, so the request is served")
			view, denied = View{}, nil
		}
	}()
	askedModel, _ := BudgetModelFromContext(ctx)
	return budget.Admit(BudgetKeyFromContext(ctx), askedModel, providers, time.Now())
}

func (m *Manager) AdmitPluginExecutor(ctx context.Context, executorID string) error {
	if m == nil {
		return nil
	}
	_, view, err := m.admitToBudget(ctx, []string{executorID})
	view.End()
	return err
}

func (m *Manager) admitRequestToBudget(ctx context.Context, steps []modelRouteStep, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (context.Context, View, error) {
	if m.activeKeyBudget() == nil {
		return ctx, View{}, m.admitChild(ctx, providersOf(steps))
	}
	return m.admitStepsToBudget(WithBudgetModel(ctx, requestedModelAliasFromOptions(opts, req.Model)), steps, opts)
}

func (m *Manager) admitStepsToBudget(ctx context.Context, steps []modelRouteStep, opts cliproxyexecutor.Options) (context.Context, View, error) {
	providers := providersOf(steps)
	if err := m.admitChild(ctx, providers); err != nil || m.activeKeyBudget() == nil {
		return ctx, View{}, err
	}
	if off := m.everyLoginOff(ctx, steps, opts); off != nil {
		return ctx, View{}, off
	}
	return m.admitToBudget(ctx, providers)
}

func providersOf(steps []modelRouteStep) []string {
	providers := make([]string, len(steps))
	for i, step := range steps {
		providers[i] = step.provider
	}
	return providers
}

func (m *Manager) selectWithinBudget(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, error) {
	steps := stepsOf([]string{provider}, model)
	ctx, view, err := m.admitStepsToBudget(ctx, steps, opts)
	if err != nil {
		return nil, nil, err
	}
	heldUntilTheRequestEnds := false
	defer func() {
		if !heldUntilTheRequestEnds {
			view.End()
		}
	}()
	auth, executor, err := m.pickNextLegacy(ctx, provider, model, opts, tried)
	if err != nil {
		err = m.budgetDenialOr(ctx, err, []string{provider}, model, opts)
		err = m.loginsOffOr(ctx, err, steps, opts)
		view.finish(m.usedUpOr(ctx, view, err, steps, opts))
		return nil, nil, err
	}
	if ctx != nil && ctx.Done() != nil {
		context.AfterFunc(ctx, view.End)
		heldUntilTheRequestEnds = true
	}
	return auth, executor, nil
}

func (m *Manager) budgetDenialOr(ctx context.Context, err error, providers []string, model string, opts cliproxyexecutor.Options) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		isRequestStopError(err) || isSchedulerRejectError(err) || IsExplicitSchedulerRejection(err) {
		return err
	}
	if denied := m.denialOfEveryLogin(ctx, providers, model, opts); denied != nil {
		return denied
	}
	return err
}

func (m *Manager) denialOfEveryLogin(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options) *BudgetDenied {
	view := budgetViewFromContext(ctx)
	if view == nil || len(view.Withheld)+len(view.RefusedProviders) == 0 {
		return nil
	}
	reachable := make(map[string]bool, len(providers))
	for _, provider := range providers {
		reachable[canonicalSchedulingProvider(provider)] = true
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	eligibility.budget = nil
	pinnedID := pinnedAuthIDFromMetadata(opts.Metadata)
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	models := registry.GetGlobalRegistry()

	var first *BudgetDenied
	openElsewhere := false
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		provider := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if isAuthDisabled(auth) || !reachable[provider] || hasUnauthorizedAuthFailure(auth) ||
			(excludeZeroWeight && authWeight(auth) <= 0) || !eligibility.allows(auth, model) ||
			(model != "" && !m.authSupportsRouteModel(models, auth, model)) {
			continue
		}
		if _, ok := m.executorLocked(provider); !ok {
			continue
		}
		denied := view.denied(auth)
		if pinnedID != "" && auth.ID != pinnedID {
			openElsewhere = openElsewhere || denied == nil
			continue
		}
		if denied == nil {
			return nil
		}
		first = earliestBudgetDenial(first, denied)
	}
	if openElsewhere && canReplayClaudeThread(opts) {
		return nil
	}
	return first
}

func canReplayClaudeThread(opts cliproxyexecutor.Options) bool {
	return opts.SourceFormat == translator.FormatClaude &&
		ojson.GetBytesNoCopy(opts.OriginalRequest, "thread.previous_message_id").String() != ""
}

func (m *Manager) LoginEnabled(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !isAuthDisabled(m.auths[id])
}

func (m *Manager) LoginProvider(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if login := m.auths[id]; login != nil {
		return login.Provider
	}
	return ""
}
