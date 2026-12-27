package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type NoLogin struct {
	err        error
	usedUp     bool
	toldWhen   bool
	providers  []string
	opensOn    string
	opens, now time.Time
}

func (e *NoLogin) UsedUp() (provider string, opens time.Time, usedUp bool) {
	return e.opensOn, e.opens, e.usedUp
}

func (e *NoLogin) NeedsNewSignIn() bool { return !e.usedUp }

func (e *NoLogin) OpensIn() (wait time.Duration, known bool) {
	return e.opens.Sub(e.now).Round(time.Second), e.usedUp && e.toldWhen
}

func (e *NoLogin) Error() string {
	if isAlreadyToldUntilWhen(e.err) {
		return e.err.Error()
	}
	const code = "auth_unavailable: "
	text := strings.TrimPrefix(e.err.Error(), code)
	if !e.usedUp {
		return fmt.Sprintf("%sGateway: every %s login needs a new sign-in: %s", code, providerNames(e.providers), text)
	}
	wait, _ := e.OpensIn()
	return fmt.Sprintf("%sGateway: every %s login has used up its limit: %s. Opens %s. (reset after %s)",
		code, providerNames(e.providers), text, e.opens.UTC().Format("2006-01-02 15:04Z"), wait)
}

func isAlreadyToldUntilWhen(err error) bool {
	_, coolingDown := errors.AsType[*modelCooldownError](err)
	return coolingDown
}

func (e *NoLogin) Unwrap() error { return e.err }

func (e *NoLogin) WithAuthError(enriched *Error) error {
	explained := *e
	cause := errors.Unwrap(e.err)
	if carrier, ok := errors.AsType[interface {
		error
		WithAuthError(*Error) error
	}](e.err); ok {
		explained.err = carrier.WithAuthError(enriched)
	} else if IsTerminalAuthError(e.err) {
		explained.err = NewTerminalAuthError(enriched, cause)
	} else {
		explained.err = WithCause(enriched, cause)
	}
	return &explained
}

type whyBlocked int

const (
	notNamed whyBlocked = iota
	limitUsedUp
	signInRefused
)

type loginBlock struct {
	why      whyBlocked
	opens    time.Time
	toldWhen bool
}

func whyLoginIsBlocked(ctx context.Context, auth *Auth, model string, now time.Time, opts cliproxyexecutor.Options) loginBlock {
	if auth.AuthKind() == AuthKindAPIKey || !isLoginProvider(canonicalSchedulingProvider(auth.Provider)) {
		return loginBlock{}
	}
	if whyGivenUp(auth, savedNote(auth), now) == signInNeeded {
		return loginBlock{why: signInRefused}
	}
	const evenWithAnExpiredToken = true
	_, reason, opens := isAuthBlockedForModelWithOptions(ctx, auth, model, now, evenWithAnExpiredToken, opts.Headers)
	if reason != blockReasonCooldown || !opens.After(now) || !isQuotaCooldownBlock(auth, model, now) {
		return loginBlock{}
	}
	if rejected, _ := claudeUnifiedCooldownForAuth(auth, model, now); rejected {
		return loginBlock{limitUsedUp, opens, true}
	}
	if refusal := usedUpRefusal(auth, model); refusal != nil {
		received := auth.UpdatedAt
		if state := existingModelState(auth, model); state != nil && state.LastError == refusal {
			received = state.UpdatedAt
		}
		if received.IsZero() {
			received = now
		}
		return loginBlock{limitUsedUp, opens, namesItsReset(refusal, received) || !isOwnBackoff(auth, model, opens, now)}
	}
	return loginBlock{}
}

func usedUpRefusal(auth *Auth, model string) *Error {
	if state := existingModelState(auth, model); state != nil && state.LastError != nil {
		if saysItIsUsedUp(state.LastError) {
			return state.LastError
		}
		oneLimitForAllModels := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota"
		if !oneLimitForAllModels {
			return nil
		}
	}
	if auth.LastError != nil && saysItIsUsedUp(auth.LastError) {
		return auth.LastError
	}
	return nil
}

func saysItIsUsedUp(refusal *Error) bool {
	return errorBodyHasPositiveQuotaClassification(refusal) || googleSaysItIsUsedUp(refusal)
}

func namesItsReset(refusal *Error, received time.Time) bool {
	return codexIsToldTheReset(refusal.Message) || googleNamesItsReset(refusal, received)
}

func codexIsToldTheReset(body string) bool {
	said := ojson.Get(body, "error")
	return said.Get("resets_at").Int() > 0 || said.Get("resets_in_seconds").Int() > 0
}

func isOwnBackoff(auth *Auth, model string, opens, now time.Time) bool {
	backoffLevel := auth.Quota.BackoffLevel
	if state := existingModelState(auth, model); state != nil {
		backoffLevel = max(backoffLevel, state.Quota.BackoffLevel)
	}
	return backoffLevel > 0 && !opens.After(now.Add(quotaBackoffMax))
}

func (m *Manager) whyNoLogin(ctx context.Context, err error, steps []modelRouteStep, opts cliproxyexecutor.Options) error {
	if err != nil && isOnCodexPath(ctx) && !codexIsToldTheReset(extractErrorBody(err)) {
		if noLogin, ok := errors.AsType[*NoLogin](m.usedUpNowOr(ctx, err, steps, opts)); ok && noLogin.toldWhen {
			return noLogin
		}
	}
	coolingDown := isAlreadyToldUntilWhen(err)
	unavailable, ok := errors.AsType[*Error](err)
	if (!ok || unavailable.Code != "auth_unavailable" && unavailable.Code != "auth_not_found") && !coolingDown || m.HomeEnabled() || isRequestStopError(err) || IsExplicitSchedulerRejection(err) {
		return err
	}
	if off := m.everyLoginOff(ctx, steps, opts); off != nil {
		return off
	}
	if !coolingDown && unavailable.Code != "auth_unavailable" {
		return err
	}
	now := time.Now()
	left := m.whatBlocksEveryLogin(ctx, steps, opts, now)
	switch {
	case len(left.usedUp) > 0:
		return left.usedUpError(err, now)
	case len(left.refused) > 0 && !coolingDown:
		return &NoLogin{err: err, providers: left.refused}
	}
	return err
}

type blockedLogins struct {
	usedUp, refused []string
	opensOn         string
	opens           time.Time
	toldWhen        bool
}

func (b blockedLogins) usedUpError(err error, now time.Time) *NoLogin {
	return &NoLogin{err: err, usedUp: true, toldWhen: b.toldWhen, providers: b.usedUp, opensOn: b.opensOn, opens: b.opens, now: now}
}

func (m *Manager) whatBlocksEveryLogin(ctx context.Context, steps []modelRouteStep, opts cliproxyexecutor.Options, now time.Time) (left blockedLogins) {
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	eligibility.budget = nil
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	cfg, models := m.runtimeConfigSnapshot(), registry.GetGlobalRegistry()

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, step := range steps {
		for _, auth := range m.auths {
			if isAuthDisabled(auth) || canonicalSchedulingProvider(executorKeyFromAuth(auth)) != step.provider ||
				(excludeZeroWeight && authWeight(auth) <= 0) ||
				!eligibility.allows(auth, step.model) || !m.listsOrIsAboutToListModel(cfg, models, auth, step.model) {
				continue
			}
			model := m.selectionModelForAuth(auth, step.model)
			block := whyLoginIsBlocked(ctx, auth, model, now, opts)
			if variant := googleVariantFor(ctx, auth, step.model, model, opts, cfg); block.why == notNamed && variant != "" {
				block = whyLoginIsBlocked(ctx, auth, variant, now, opts)
			}
			switch block.why {
			case limitUsedUp:
				left.usedUp = append(left.usedUp, step.provider)
				if left.opens.IsZero() || block.opens.Before(left.opens) {
					left.opensOn, left.opens, left.toldWhen = step.provider, block.opens, block.toldWhen
				}
			case signInRefused:
				left.refused = append(left.refused, step.provider)
			default:
				return blockedLogins{}
			}
		}
	}
	return left
}

func (m *Manager) whyTheCallFailed(ctx context.Context, view View, err error, steps []modelRouteStep, opts cliproxyexecutor.Options) error {
	if saysThatNoLoginIsLeft(err) {
		return err
	}
	return m.usedUpOr(ctx, view, err, steps, opts)
}

func isOnCodexPath(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	call, ok := ctx.Value("gin").(*gin.Context)
	return ok && call != nil && refusalPathOf(call.Request) == codexPath
}

func (m *Manager) usedUpOr(ctx context.Context, view View, err error, steps []modelRouteStep, opts cliproxyexecutor.Options) error {
	if view.reportFailed == nil {
		return err
	}
	return m.usedUpNowOr(ctx, err, steps, opts)
}

func (m *Manager) usedUpNowOr(ctx context.Context, err error, steps []modelRouteStep, opts cliproxyexecutor.Options) error {
	if err == nil || m.HomeEnabled() || isRequestStopError(err) || IsExplicitSchedulerRejection(err) {
		return err
	}
	err = unwrapExecutionBoundaryError(err)
	if _, refused := errors.AsType[*BudgetDenied](err); refused {
		return err
	}
	if _, explained := errors.AsType[*NoLogin](err); explained {
		return err
	}
	if statusCodeFromError(err) != http.StatusTooManyRequests && !saysThatNoLoginIsLeft(err) {
		return err
	}
	now := time.Now()
	if left := m.whatBlocksEveryLogin(ctx, steps, opts, now); len(left.usedUp) > 0 {
		return left.usedUpError(err, now)
	}
	return err
}

func saysThatNoLoginIsLeft(err error) bool {
	unavailable, ok := errors.AsType[*Error](err)
	return ok && unavailable.Code == "auth_unavailable" || isAlreadyToldUntilWhen(err)
}

type streamFailureContextKey struct{}

func (m *Manager) reportingStreamFailures(ctx context.Context, view View, steps []modelRouteStep, opts cliproxyexecutor.Options) context.Context {
	if view.reportFailed == nil {
		return ctx
	}
	whatSelectionNeeds := cliproxyexecutor.Options{SourceFormat: opts.SourceFormat, Metadata: opts.Metadata, Headers: opts.Headers}
	return context.WithValue(ctx, streamFailureContextKey{}, func(err error) {
		current := view
		if turn, ok := ctx.Value(budgetTurnContextKey{}).(*BudgetTurn); ok {
			if reserved := turn.turns.reservationOfTheTurnThatFails(); reserved.reportFailed != nil {
				current = reserved
			}
		}
		current.ReportFailure(m.usedUpOr(ctx, current, err, steps, whatSelectionNeeds), time.Now())
	})
}

func reportStreamFailure(ctx context.Context, err error) {
	if ctx == nil {
		return
	}
	if report, ok := ctx.Value(streamFailureContextKey{}).(func(error)); ok {
		report(err)
	}
}

func stepsOf(providers []string, model string) (steps []modelRouteStep) {
	for _, provider := range providers {
		if step := (modelRouteStep{model, canonicalSchedulingProvider(provider)}); !slices.Contains(steps, step) {
			steps = append(steps, step)
		}
	}
	return steps
}
