package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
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

// WithModelRoutingExempt preserves a caller's explicit provider or executor decision.
func WithModelRoutingExempt(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelRoutingExemptKey{}, true)
}

// WithModelRouteProviderResolver supplies the providers that can serve a fallback
// model (including its thinking suffix) for this request's entry protocol.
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
	i := slices.IndexFunc(cfg.ModelRouting.Routes, func(route internalconfig.ModelRoute) bool {
		return strings.EqualFold(route.Model, parsed.ModelName)
	})
	if i < 0 {
		return modelRoutePlan{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.modelRoutingExempt(ctx, providers, req, opts) {
		return modelRoutePlan{}, false
	}

	route := cfg.ModelRouting.Routes[i]
	var plan modelRoutePlan
	plan.reserve.low, plan.reserve.recoverAbove = cfg.ModelRouting.QuotaThresholds()
	plan.reserve.resetSoon = cfg.ModelRouting.ResetSoon()
	plan.addModel(req.Model, providers, route.Providers)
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
		plan.addModel(model, registered, target.Providers)
	}
	return plan, len(plan.steps) != 0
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
	if committedAntigravityCredentialID(ctx) != "" || signedAntigravityFailoverRestrictedToAntigravity(ctx) ||
		cliproxysession.ExtractAntigravityContinuationTokenFromRequest(req.Payload) != "" ||
		cliproxysession.ExtractAntigravityContinuationTokenFromRequest(opts.OriginalRequest) != "" {
		return true
	}
	// Check all original providers before splitting them into individual steps.
	// A later provider may own this continuation even when the first one does not.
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

// Each step uses the existing scheduler for one provider. Only the local
// preflight and refusal set know about low (as opposed to exhausted) logins.
type modelRouteCredentials struct {
	usable    int
	lowIDs    []string
	exhausted bool
}

func (m *Manager) routeStepCredentials(ctx context.Context, step modelRouteStep, opts cliproxyexecutor.Options, plan modelRoutePlan, now time.Time) modelRouteCredentials {
	var view modelRouteCredentials
	eligible := authSelectionEligibilityForRequest(ctx, opts)
	excludeZero := selectorExcludesZeroWeight(m.Selector())
	reg := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if isAuthDisabled(auth) || canonicalSchedulingProvider(executorKeyFromAuth(auth)) != step.provider {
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
		model := m.selectionModelForAuth(auth, step.model)
		if blocked, reason, next := isAuthBlockedForModelForRequest(ctx, auth, model, now, opts.Headers); blocked {
			if reason == blockReasonCooldown || next.After(now) {
				view.exhausted = true
			}
			continue
		}
		view.usable++
		scope := ""
		if step.provider == "antigravity" {
			// Mirror the executor's catalog selection using only the model suffix.
			level := thinking.RequestedAntigravityThinkingLevel(nil, opts.SourceFormat.String(), model)
			selected := SelectAntigravityModel(ctx, auth, thinking.ParseSuffix(model).ModelName, string(level), m.runtimeConfigSnapshot())
			scope = strings.ToLower(strings.TrimSpace(selected.ID))
		}
		if m.modelRouteQuota.isLow(auth, scope, now, plan.reserve) {
			view.lowIDs = append(view.lowIDs, auth.ID)
		}
	}
	return view
}

type modelRouteExecution struct {
	hasLater bool
	// A replay guard can stop on a prior error that carries no stop marker.
	stopped bool
}

func activeModelRoute(ctx context.Context) *modelRouteExecution {
	if ctx == nil {
		return nil
	}
	step, _ := ctx.Value(modelRouteExecutionKey{}).(*modelRouteExecution)
	return step
}

func modelRouteContext(ctx context.Context, lowIDs []string, hasLater bool) context.Context {
	ctx = WithFreshRequestContinuitySession(ctx)
	ctx = context.WithValue(ctx, requestRefusedAuthsContextKey{}, make(map[string]struct{}, len(lowIDs)))
	ctx = context.WithValue(ctx, requestRetryRefusedAuthsContextKey{}, make(map[string]struct{}))
	for _, id := range lowIDs {
		recordRequestRefusedAuth(ctx, id)
	}
	return context.WithValue(ctx, modelRouteExecutionKey{}, &modelRouteExecution{hasLater: hasLater})
}

const (
	routeLowQuota      = "low_quota"
	routeExhausted     = "exhausted"
	routeNoCredentials = "no_credentials"
	routeQuotaError    = "quota_error"
)

// A nonempty reason permits the next step. Local selection errors can carry
// a server status, so distinguish them from upstream failures by type.
func modelRouteFallbackReason(err error) string {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		IsContinuityTerminatedError(err) || isTerminalRequestStopError(err) || isCredentialTerminatedError(err) ||
		IsTerminalAuthError(err) || IsExplicitSchedulerRejection(err) || isRequestInvalidError(err) {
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
	var lastErr, quotaErr error
	var lowSteps []modelRouteStep
	var reason string
	steps := plan.steps
	for pass := 0; pass < 2; pass++ {
		relaxed := pass == 1
		if relaxed {
			steps = lowSteps
		}
		for i, step := range steps {
			if err := ctx.Err(); err != nil {
				return zero, err
			}
			view := m.routeStepCredentials(ctx, step, opts, plan, time.Now())
			if view.usable == 0 {
				reason = routeNoCredentials
				if view.exhausted {
					reason = routeExhausted
				}
				continue
			}
			if !relaxed && len(view.lowIDs) > 0 {
				// Even a partially low step can have usable logins left after
				// its non-low logins fail. Revisit it in the original order.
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
			stepCtx := modelRouteContext(ctx, view.lowIDs, hasLater)
			stepReq := req
			stepReq.Model = step.model
			stepOpts := ensureRequestedModelMetadata(opts, req.Model)
			if !sameCanonicalModelKey(step.model, req.Model) {
				// Match payload rules and attribute usage to the fallback ID.
				// A same-model provider switch keeps the client's alias.
				stepOpts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = step.model
				delete(stepOpts.Metadata, cliproxyexecutor.AuthSelectionModelMetadataKey)
			}
			// Retain ownership acquired inside the direct path, including after
			// an interceptor introduces signed or bound request material.
			if step.provider == "antigravity" {
				stepCtx = withAntigravityRequestCredentialTracking(stepCtx, stepReq, stepOpts)
			}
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
			if activeModelRoute(stepCtx).stopped || committedAntigravityCredentialID(stepCtx) != "" || signedAntigravityFailoverRestrictedToAntigravity(stepCtx) {
				return zero, err
			}
			reason = modelRouteFallbackReason(err)
			if reason == "" {
				return zero, err
			}
			if reason == routeQuotaError {
				quotaErr = err
			}
			lastErr = err
		}
	}
	if quotaErr != nil {
		return zero, quotaErr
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
		return streamErrorResult(bootstrap.Headers(), err), nil
	}
	return nil, err
}

// Delay creation of the synthetic error stream until the last routing decision.
// No returned stream is probed or read by the router.
func streamBootstrapFailure(ctx context.Context, bootstrap *streamBootstrapError, err error) (*cliproxyexecutor.StreamResult, error) {
	if activeModelRoute(ctx) != nil {
		return nil, err
	}
	return streamErrorResult(bootstrap.Headers(), err), nil
}
