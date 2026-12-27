package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type modelRoutingExemptKey struct{}
type modelRouteResolverKey struct{}
type modelRouteExecutionKey struct{}

func WithModelRoutingExempt(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelRoutingExemptKey{}, true)
}

func WithModelRouteProviderResolver(ctx context.Context, resolve func(string) []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelRouteResolverKey{}, resolve)
}

type modelRouteStep struct {
	model, provider string
}

type modelRoutePlan struct {
	steps   []modelRouteStep
	reserve quotaReserve
}

func (m *Manager) modelRoutePlan(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (modelRoutePlan, bool) {
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil || !cfg.ModelRouting.Enabled || cfg.Home.Enabled {
		return modelRoutePlan{}, false
	}
	parsed := thinking.ParseSuffix(strings.TrimSpace(req.Model))
	route, ok := m.modelRoute(parsed.ModelName)
	if !ok {
		return modelRoutePlan{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(modelRoutingExemptKey{}) != true {
		noteModelsOfTurn(ctx, req.Model, req.Model)
	}
	if m.modelRoutingExempt(ctx, providers, req, opts) {
		return modelRoutePlan{}, false
	}
	goesOn := !slices.Contains(route.ExceptKeys, BudgetKeyFromContext(ctx))
	if !goesOn {
		route.Fallbacks = nil
	}

	var plan modelRoutePlan
	plan.reserve.low, plan.reserve.recoverAbove = cfg.ModelRouting.QuotaThresholds()
	plan.reserve.resetSoon = cfg.ModelRouting.ResetSoon()
	m.addModelToPlan(&plan, req.Model, providers, route.Providers)
	if !goesOn && len(plan.steps) == 0 {
		plan.addModel(req.Model, route.Providers, route.Providers)
	}
	resolve, _ := ctx.Value(modelRouteResolverKey{}).(func(string) []string)
	for _, target := range route.Fallbacks {
		model := target.Model
		if parsed.HasSuffix {
			model += "(" + parsed.RawSuffix + ")"
		}
		var registered []string
		if resolve != nil {
			registered = resolve(model)
		} else {
			registered = slices.DeleteFunc(util.GetProviderName(target.Model), func(provider string) bool {
				return canonicalSchedulingProvider(provider) == "gemini-interactions"
			})
		}
		m.addModelToPlan(&plan, model, registered, target.Providers)
	}
	switchedOn := slices.DeleteFunc(slices.Clone(plan.steps), func(step modelRouteStep) bool {
		return len(m.disabledLoginsOf(ctx, step, opts).providers) > 0
	})
	if len(switchedOn) > 0 {
		plan.steps = switchedOn
	}
	return plan, len(plan.steps) != 0
}

func (m *Manager) modelRoute(model string) (internalconfig.ModelRoute, bool) {
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil || !cfg.ModelRouting.Enabled {
		return internalconfig.ModelRoute{}, false
	}
	i := slices.IndexFunc(cfg.ModelRouting.Routes, func(route internalconfig.ModelRoute) bool {
		return strings.EqualFold(route.Model, model)
	})
	if i < 0 {
		return internalconfig.ModelRoute{}, false
	}
	return cfg.ModelRouting.Routes[i], true
}

func (m *Manager) addModelToPlan(plan *modelRoutePlan, model string, registered, allowlist []string) {
	before := len(plan.steps)
	plan.addModel(model, registered, allowlist)
	if len(plan.steps) == before {
		plan.addModel(model, m.disabledLogins(model, func(auth *Auth) bool { return allowsProvider(allowlist, auth) }).providers, allowlist)
	}
}

func (m *Manager) modelRoutingExempt(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	if session := continuitySessionFromContext(ctx); session != nil && session.terminated {
		return true
	}
	if ctx.Value(modelRoutingExemptKey{}) == true || pinnedAuthIDFromMetadata(opts.Metadata) != "" || pinnedAuthIDFromMetadata(req.Metadata) != "" {
		return true
	}
	if requireImageGenerationFromMetadata(opts.Metadata) || requireImageGenerationFromMetadata(req.Metadata) {
		return true
	}
	for _, format := range [...]sdktranslator.Format{req.Format, opts.SourceFormat, opts.ResponseFormat} {
		switch strings.ToLower(strings.TrimSpace(format.String())) {
		case "openai-image", "openai-speech", sdktranslator.FormatOpenAIDecisions.String():
			return true
		}
	}
	if opts.SourceFormat == sdktranslator.FormatClaude && ojson.GetBytesNoCopy(req.Payload, "thread.previous_message_id").String() != "" {
		return true
	}
	if mustStayOnAntigravity(ctx) ||
		cliproxysession.ExtractAntigravityContinuationTokenFromRequest(req.Payload) != "" ||
		cliproxysession.ExtractAntigravityContinuationTokenFromRequest(opts.OriginalRequest) != "" {
		return true
	}
	req, opts = cliproxysession.Enrich(req, opts)
	providers = m.normalizeProviders(providers)
	if hasAntigravityProvider(providers) {
		for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
			if bound, _ := classifyAntigravityRequestMaterialForFormat(opts.SourceFormat, payload); bound {
				return true
			}
		}
	}
	bound, err := m.withContinuationAuth(ctx, providers, req, opts)
	return err != nil || pinnedAuthIDFromMetadata(bound.Metadata) != ""
}

func (plan *modelRoutePlan) addModel(model string, registered, allowlist []string) {
	available := make(map[string]bool, len(registered))
	for _, name := range registered {
		if provider := canonicalSchedulingProvider(name); provider != "" && provider != "xai" {
			available[provider] = true
		}
	}
	preferred := allowlist
	if len(preferred) == 0 {
		preferred = nativeModelProviders(model)
	}
	for _, name := range preferred {
		provider := canonicalSchedulingProvider(name)
		if available[provider] {
			plan.steps = append(plan.steps, modelRouteStep{model, provider})
			delete(available, provider)
		}
	}
	if len(allowlist) == 0 {
		for _, provider := range slices.Sorted(maps.Keys(available)) {
			plan.steps = append(plan.steps, modelRouteStep{model, provider})
		}
	}
}

func nativeModelProviders(model string) []string {
	model = strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(model, "claude-"):
		return []string{"claude"}
	case strings.HasPrefix(model, "gpt-"), strings.HasPrefix(model, "codex-"),
		len(model) >= 2 && model[0] == 'o' && model[1] >= '0' && model[1] <= '9':
		return []string{"codex"}
	case strings.HasPrefix(model, "gemini-"):
		return []string{"gemini", "vertex", "gemini-cli", "aistudio"}
	default:
		return nil
	}
}

type modelRouteCredentials struct {
	usable    int
	lowIDs    []string
	exhausted bool
	retryAt   time.Time
}

func (m *Manager) routeStepCredentials(ctx context.Context, step modelRouteStep, opts cliproxyexecutor.Options, plan modelRoutePlan, now time.Time, round int) modelRouteCredentials {
	var view modelRouteCredentials
	eligible := authSelectionEligibilityForRequest(ctx, opts)
	selector := m.Selector()
	excludeZero := selectorExcludesZeroWeight(selector)
	var boundID string
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil && affinity.rebindNeverForModel(step.model) {
		var bound bool
		boundID, bound = affinity.peekRequestBinding([]string{step.provider}, step.model, opts)
		if bound && boundID == "" {
			return view
		}
	}
	reg := registry.GetGlobalRegistry()
	keyHoldsReplaceReserve := m.budgetHoldsInForce(step.provider, now)
	retries, _, maxWait := m.retrySettings()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if isAuthDisabled(auth) || canonicalSchedulingProvider(executorKeyFromAuth(auth)) != step.provider ||
			(boundID != "" && auth.ID != boundID) || !RequestRetryRoundAllowed(auth, round, retries) ||
			!loginCanRetry(ctx, auth, opts.Headers) {
			continue
		}
		if _, ok := m.executorLocked(executorKeyFromAuth(auth)); !ok {
			if _, ok := m.executorLocked(step.provider); !ok {
				continue
			}
		}
		if (excludeZero && authWeight(auth) <= 0) || !eligible.allows(auth, step.model) || !m.authSupportsRouteModel(reg, auth, step.model) {
			continue
		}
		model := m.retryModelForAuth(ctx, auth, step.model)
		if blocked, reason, next := isAuthBlockedForModelForRequest(ctx, auth, model, now, opts.Headers); blocked {
			if reason == blockReasonCooldown || next.After(now) {
				view.exhausted = true
				if next.After(now) && next.Sub(now) <= maxWait && (view.retryAt.IsZero() || next.Before(view.retryAt)) &&
					whyLoginIsBlocked(ctx, auth, model, now, opts).why == notNamed {
					if retry, _ := retryRoundAvailabilityForAuthForRequest(ctx, auth, model, now, opts.Headers); retry {
						view.retryAt = next
					}
				}
			}
			continue
		}
		view.usable++
		scope := ""
		if step.provider == "antigravity" {
			levelOfSuffix := thinking.RequestedAntigravityThinkingLevel(nil, opts.SourceFormat.String(), model)
			selected := SelectAntigravityModel(ctx, auth, thinking.ParseSuffix(model).ModelName, string(levelOfSuffix), m.runtimeConfigSnapshot())
			scope = strings.ToLower(strings.TrimSpace(selected.ID))
		}
		if m.modelRouteQuota.isLow(auth, scope, now, plan.reserve) && !keyHoldsReplaceReserve {
			view.lowIDs = append(view.lowIDs, auth.ID)
		}
	}
	return view
}

type modelRouteExecution struct {
	deferWait bool
	retryAt   time.Time
	retryNow  bool
	reached   atomic.Bool
	stopped   bool
	round     int
	step      modelRouteStep
}

func modelRouteRound(ctx context.Context) int {
	if step := activeModelRoute(ctx); step != nil {
		return step.round
	}
	return 0
}

func mustStayOnAntigravity(ctx context.Context) bool {
	return committedAntigravityCredentialID(ctx) != "" || signedAntigravityFailoverRestrictedToAntigravity(ctx)
}

func activeModelRoute(ctx context.Context) *modelRouteExecution {
	if ctx == nil {
		return nil
	}
	step, _ := ctx.Value(modelRouteExecutionKey{}).(*modelRouteExecution)
	return step
}

func modelRouteContext(ctx context.Context, lowIDs []string, deferWait bool) context.Context {
	ctx = WithFreshRequestContinuitySession(ctx)
	ctx = context.WithValue(ctx, requestRefusedAuthsContextKey{}, make(map[string]struct{}, len(lowIDs)))
	for _, id := range lowIDs {
		recordRequestRefusedAuth(ctx, id)
	}
	return context.WithValue(ctx, modelRouteExecutionKey{}, &modelRouteExecution{deferWait: deferWait})
}

const (
	routeLowQuota      = "low_quota"
	routeExhausted     = "exhausted"
	routeNoCredentials = "no_credentials"
	routeQuotaError    = "quota_error"
	routeWithheld      = "key_budget"
)

func modelRouteStopped(err error) bool {
	return err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		IsContinuityTerminatedError(err) || isTerminalRequestStopError(err) || isCredentialTerminatedError(err) ||
		IsTerminalAuthError(err) || IsExplicitSchedulerRejection(err) || isRequestInvalidError(err)
}

func modelRouteFallbackReason(err error) string {
	if _, ok := errors.AsType[*BudgetDenied](err); ok {
		return routeWithheld
	}
	if modelRouteStopped(err) {
		return ""
	}
	if _, ok := errors.AsType[*modelCooldownError](err); ok {
		return routeExhausted
	}
	if _, ok := errors.AsType[*authUnavailableError](err); ok {
		return routeNoCredentials
	}
	status := statusCodeFromError(err)
	if status == http.StatusTooManyRequests || isPositiveQuotaRejectionError(err) {
		return routeQuotaError
	}
	if status != 0 {
		return ""
	}
	code := strings.ToLower(errorCodeFromError(err))
	if isAuthUnavailableError(err) || isSchedulerRejectError(err) || code == "auth_not_found" {
		return routeNoCredentials
	}
	if errorBodyHasPositiveQuotaClassification(err) || (code != "" && !isCredentialScopedError(err) && hasPositiveQuotaErrorMetadata(err)) {
		return routeQuotaError
	}
	return ""
}

func executeModelRoute[T any](m *Manager, ctx context.Context, plan modelRoutePlan, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	direct func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options) (T, error),
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = withRequestRefusedAuths(ctx)
	contexts := make(map[modelRouteStep]context.Context, len(plan.steps))
	for _, step := range plan.steps {
		contexts[step] = ctx
		if step.provider == "antigravity" {
			stepCtx := context.WithValue(ctx, requestRetryRefusedAuthsContextKey{}, maps.Clone(requestRetryRefusedAuthsFromContext(ctx)))
			contexts[step] = context.WithValue(stepCtx, antigravityAttemptedModelsContextKey{}, &antigravityAttemptedModels{})
		}
	}
	var answer error
	var received time.Time
	for round := 0; ; round++ {
		pass := routePass{round: round, contexts: contexts}
		response, err := executeRoutePass(m, ctx, plan, req, opts, direct, &pass)
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if !pass.complete {
			return zero, err
		}
		if answer == nil || pass.reached {
			answer, received = err, time.Now()
		}
		pass.checkSkipped(m, plan, opts)
		if pass.opens.IsZero() {
			if pass.retryNow {
				continue
			}
			return zero, remainingRouteRefusal(answer, received)
		}
		_, _, maxWait := m.retrySettings()
		if errWait := waitForLoggedCooldown(ctx, pass.step, time.Until(pass.opens), maxWait); errWait != nil {
			return zero, errWait
		}
	}
}

func remainingRouteRefusal(err error, received time.Time) error {
	switch e := err.(type) {
	case *modelCooldownError:
		copy := *e
		copy.resetIn = max(0, e.resetIn-time.Since(received))
		return &copy
	case *NoLogin:
		copy := *e
		copy.now = time.Now()
		copy.err = remainingRouteRefusal(copy.err, received)
		return &copy
	}
	return err
}

type routePass struct {
	round    int
	complete bool
	reached  bool
	retryNow bool
	step     modelRouteStep
	opens    time.Time
	contexts map[modelRouteStep]context.Context
	skipped  []modelRouteStep
}

func (pass *routePass) consider(step modelRouteStep, opens time.Time) {
	if !opens.IsZero() && (pass.opens.IsZero() || opens.Before(pass.opens)) {
		pass.step, pass.opens = step, opens
	}
}

func (pass *routePass) checkSkipped(m *Manager, plan modelRoutePlan, opts cliproxyexecutor.Options) {
	now := time.Now()
	for _, step := range pass.skipped {
		view := m.routeStepCredentials(pass.contexts[step], step, opts, plan, now, pass.round+1)
		if view.usable > 0 {
			pass.consider(step, now)
			return
		}
		pass.consider(step, view.retryAt)
	}
}

func executeRoutePass[T any](m *Manager, ctx context.Context, plan modelRoutePlan, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	direct func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options) (T, error), pass *routePass,
) (T, error) {
	var zero T
	var lastErr, quotaErr error
	var budgetDenied *BudgetDenied
	var lowSteps []modelRouteStep
	var reason string
	steps := plan.steps
	for _, relaxed := range []bool{false, true} {
		if relaxed {
			steps = lowSteps
		}
		for i, step := range steps {
			if err := ctx.Err(); err != nil {
				return zero, err
			}
			view := m.routeStepCredentials(pass.contexts[step], step, opts, plan, time.Now(), pass.round)
			if view.usable == 0 {
				reason = routeNoCredentials
				if view.exhausted {
					reason = routeExhausted
					pass.skipped = append(pass.skipped, step)
				}
				if denied := m.denialOfEveryLogin(ctx, []string{step.provider}, step.model, opts); denied != nil {
					reason = routeWithheld
					budgetDenied = earliestBudgetDenial(budgetDenied, denied)
				}
				continue
			}
			if !relaxed && len(view.lowIDs) > 0 {
				lowSteps = append(lowSteps, step)
				if len(view.lowIDs) == view.usable {
					reason = routeLowQuota
					continue
				}
			}
			if relaxed {
				view.lowIDs = nil
			}
			hasLater := i+1 < len(steps) || (!relaxed && len(lowSteps) > 0)
			routeWaits := len(plan.steps) > 1 || pass.round > 0
			stepCtx := modelRouteContext(pass.contexts[step], view.lowIDs, routeWaits || hasLater)
			execution := activeModelRoute(stepCtx)
			execution.round, execution.step = pass.round, step
			stepReq := req
			stepReq.Model = step.model
			stepOpts := ensureRequestedModelMetadata(opts, req.Model)
			if !sameCanonicalModelKey(step.model, req.Model) {
				stepOpts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = step.model
				delete(stepOpts.Metadata, cliproxyexecutor.AuthSelectionModelMetadataKey)
			}
			if step.provider == "antigravity" {
				stepCtx = withAntigravityRequestCredentialTracking(stepCtx, stepReq, stepOpts)
			}
			noteModelsOfTurn(ctx, req.Model, step.model)
			response, err := direct(stepCtx, []string{step.provider}, stepReq, stepOpts)
			if err == nil {
				if step != plan.steps[0] || step.model != req.Model {
					if reason == "" {
						reason = routeNoCredentials
					}
					logEntryWithRequestID(ctx).WithFields(log.Fields{
						"requested_model": req.Model, "served_model": step.model, "provider": step.provider, "reason": reason,
					}).Info("model routing switched upstream")
				}
				return response, nil
			}
			if errCtx := ctx.Err(); errCtx != nil {
				return zero, errCtx
			}
			if execution.stopped || mustStayOnAntigravity(stepCtx) {
				return zero, err
			}
			if !execution.deferWait {
				return zero, err
			}
			pass.reached = pass.reached || execution.reached.Load() || hasUpstreamExecutionAttempt(err)
			pass.consider(step, execution.retryAt)
			pass.retryNow = pass.retryNow || execution.retryNow
			reason = modelRouteFallbackReason(err)
			if reason == "" {
				pass.complete = !hasLater && isRequestRetryRoundError(err) && !modelRouteStopped(err)
				return zero, err
			}
			if denied, ok := errors.AsType[*BudgetDenied](err); ok {
				budgetDenied = earliestBudgetDenial(budgetDenied, denied)
				continue
			}
			if reason == routeQuotaError {
				quotaErr = err
			}
			lastErr = err
		}
	}
	pass.complete = true
	if quotaErr != nil {
		return zero, quotaErr
	}
	if budgetDenied != nil && (lastErr == nil || modelRouteFallbackReason(lastErr) == routeNoCredentials) {
		return zero, budgetDenied
	}
	if lastErr == nil {
		lastErr = &Error{Code: "auth_unavailable", Message: "no auth available"}
	}
	return zero, lastErr
}

func (m *Manager) executeRouted(ctx context.Context, plan modelRoutePlan, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	resp, err := executeModelRoute(m, ctx, plan, req, opts, m.executeDirect)
	return resp, unwrapExecutionBoundaryError(err)
}

func (m *Manager) executeRoutedStream(ctx context.Context, plan modelRoutePlan, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	result, err := executeModelRoute(m, ctx, plan, req, opts, m.executeStreamDirect)
	if err == nil {
		return result, nil
	}
	if isTerminalRequestStopError(err) {
		return nil, unwrapStoppedStreamError(err)
	}
	if bootstrap, ok := errors.AsType[*streamBootstrapError](err); ok && bootstrap != nil {
		if modelRouteFallbackReason(err) == "" {
			bootstrap.modelRouteTerminal = true
		}
		return streamBootstrapFailure(ctx, bootstrap, err)
	}
	return nil, err
}

func streamBootstrapFailure(ctx context.Context, bootstrap *streamBootstrapError, err error) (*cliproxyexecutor.StreamResult, error) {
	if activeModelRoute(ctx) != nil {
		return nil, err
	}
	if ctx != nil {
		if waits, ok := ctx.Value(cooldownWaitKey{}).(*cooldownWaits); ok {
			waits.bootstrapFailed = true
		}
	}
	reportStreamFailure(ctx, err)
	return streamErrorResult(bootstrap.Headers(), err), nil
}
