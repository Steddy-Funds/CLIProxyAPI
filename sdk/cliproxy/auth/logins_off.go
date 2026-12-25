package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	loginsOffCode         = "gateway_logins_off"
	removedByTheDashboard = "removed via management api"
)

var loginProviders = []struct{ id, name string }{{"claude", "Claude"}, {"codex", "Codex"}, {"antigravity", "Antigravity"}}

var loginsOffStatus = map[refusalPath]struct {
	status    int
	errorType string
}{
	messagesPath: {http.StatusForbidden, "permission_error"},
	codexPath:    {http.StatusBadRequest, "invalid_request_error"},
	otherPath:    {http.StatusServiceUnavailable, "api_error"},
}

type LoginsOff struct{ Providers []string }

type loginsOffError struct {
	Type     string `json:"type"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Provider string `json:"provider"`
}

type loginsOffBody struct {
	Type    string            `json:"type,omitempty"`
	Status  int               `json:"status,omitempty"`
	Error   loginsOffError    `json:"error"`
	Headers map[string]string `json:"headers,omitempty"`
}

func (o *LoginsOff) Error() string {
	return fmt.Sprintf("Gateway: every %s login is switched off in the gateway's dashboard. Switch one on to go on. Signing in again won't help.", providerNames(o.Providers))
}

func providerNames(providers []string) string {
	var names []string
	for _, provider := range loginProviders {
		if slices.Contains(providers, provider.id) {
			names = append(names, provider.name)
		}
	}
	if last := len(names) - 1; last > 1 {
		return strings.Join(names[:last], ", ") + " and " + names[last]
	}
	return strings.Join(names, " and ")
}

func (o *LoginsOff) StatusCode() int { return loginsOffStatus[otherPath].status }

func (o *LoginsOff) body(path refusalPath) loginsOffBody {
	return loginsOffBody{Error: loginsOffError{
		Type: loginsOffStatus[path].errorType, Code: loginsOffCode, Message: o.Error(), Provider: strings.Join(o.Providers, ","),
	}}
}

func (o *LoginsOff) answer(path refusalPath, _ time.Time) refusalAnswer {
	body := o.body(path)
	if path == messagesPath {
		body.Type = "error"
	}
	return refusalAnswer{status: loginsOffStatus[path].status, body: mustMarshal(body)}
}

func (o *LoginsOff) websocketFrame(time.Time) []byte {
	frame := o.body(codexPath)
	frame.Type, frame.Status = "error", loginsOffStatus[codexPath].status
	frame.Headers = map[string]string{"x-should-retry": "false"}
	return mustMarshal(frame)
}

func (m *Manager) LoginsOffForUnroutable(model string) (off *LoginsOff, routeGoesOnFrom []string) {
	if m == nil || m.HomeEnabled() {
		return nil, nil
	}
	model = strings.TrimSpace(model)
	route, _ := m.modelRoute(thinking.ParseSuffix(model).ModelName)
	cfg, models := m.runtimeConfigSnapshot(), registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	off = loginsOffOf(m.switchedOffProvidersLocked(cfg, models, model, route.Providers))
	switch {
	case len(route.Fallbacks) == 0:
		return off, nil
	case off != nil:
		return off, off.Providers
	}
	return nil, m.providersOfferingModelLocked(cfg, models, model, route.Providers)
}

func (m *Manager) switchedOffProviders(model string, allowed []string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.switchedOffProvidersLocked(m.runtimeConfigSnapshot(), registry.GetGlobalRegistry(), model, allowed)
}

func (m *Manager) switchedOffProvidersLocked(cfg *config.Config, models *registry.ModelRegistry, model string, allowed []string) []string {
	off, another := m.loginsOffLocked(cfg, models, model, func(auth *Auth) bool { return allowsProvider(allowed, auth) })
	if another {
		return nil
	}
	return off
}

func allowsProvider(allowed []string, auth *Auth) bool {
	return len(allowed) == 0 || slices.ContainsFunc(allowed, func(provider string) bool {
		return canonicalSchedulingProvider(provider) == canonicalSchedulingProvider(auth.Provider)
	})
}

func (m *Manager) providersOfferingModelLocked(cfg *config.Config, models *registry.ModelRegistry, model string, allowed []string) (providers []string) {
	for _, auth := range m.auths {
		provider := canonicalSchedulingProvider(auth.Provider)
		if isLoginProvider(provider) && !isAuthDisabled(auth) && allowsProvider(allowed, auth) &&
			!slices.Contains(providers, provider) && m.listsOrIsAboutToListModel(cfg, models, auth, model) {
			providers = append(providers, provider)
		}
	}
	return providers
}

func (m *Manager) listsOrIsAboutToListModel(cfg *config.Config, models *registry.ModelRegistry, auth *Auth, model string) bool {
	return m.isAboutToListModel(cfg, models, auth, model) || m.authSupportsRouteModel(models, auth, model)
}

func (m *Manager) isAboutToListModel(cfg *config.Config, models *registry.ModelRegistry, auth *Auth, model string) bool {
	return len(models.GetModelsForClient(auth.ID)) == 0 &&
		(canonicalSchedulingProvider(auth.Provider) == "antigravity" || m.couldServe(cfg, auth, model))
}

func (m *Manager) loginsOffOr(ctx context.Context, err error, steps []modelRouteStep, opts cliproxyexecutor.Options) error {
	if _, refused := errors.AsType[*BudgetDenied](err); refused || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if off := m.everyLoginOff(ctx, steps, opts); off != nil {
		return off
	}
	return err
}

func (m *Manager) everyLoginOff(ctx context.Context, steps []modelRouteStep, opts cliproxyexecutor.Options) *LoginsOff {
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	eligibility.budget = nil
	var providers []string
	for _, step := range steps {
		off, another := m.loginsOff(step.model, func(auth *Auth) bool {
			return canonicalSchedulingProvider(auth.Provider) == step.provider && eligibility.allows(auth, step.model)
		})
		if another || len(off) == 0 {
			return nil
		}
		providers = append(providers, off...)
	}
	return loginsOffOf(providers)
}

func loginsOffOf(providers []string) *LoginsOff {
	off := &LoginsOff{}
	for _, provider := range loginProviders {
		if slices.Contains(providers, provider.id) {
			off.Providers = append(off.Providers, provider.id)
		}
	}
	if len(off.Providers) == 0 {
		return nil
	}
	return off
}

func (m *Manager) loginsOff(model string, considered func(*Auth) bool) (off []string, another bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loginsOffLocked(m.runtimeConfigSnapshot(), registry.GetGlobalRegistry(), model, considered)
}

func (m *Manager) loginsOffLocked(cfg *config.Config, models *registry.ModelRegistry, model string, considered func(*Auth) bool) (off []string, another bool) {
	switchedOn := map[string]bool{}
	for _, auth := range m.auths {
		provider := canonicalSchedulingProvider(auth.Provider)
		if !isLoginProvider(provider) || strings.EqualFold(strings.TrimSpace(auth.StatusMessage), removedByTheDashboard) || !considered(auth) {
			continue
		}
		if !isAuthDisabled(auth) {
			switchedOn[provider] = true
			if m.listsOrIsAboutToListModel(cfg, models, auth, model) {
				return nil, true
			}
			continue
		}
		if !m.couldServe(cfg, auth, model) {
			continue
		}
		if !switchedOffByHand(auth) {
			return nil, true
		}
		off = append(off, provider)
	}
	return slices.DeleteFunc(off, func(provider string) bool { return switchedOn[provider] }), false
}

func isLoginProvider(id string) bool {
	for _, provider := range loginProviders {
		if provider.id == id {
			return true
		}
	}
	return false
}

func switchedOffByHand(auth *Auth) bool {
	return isAuthDisabled(auth) && authMetadataString(auth, antigravityTOSDisabledReasonKey) == "" &&
		!hasClaudeAccountOnHoldDisabled(auth) && !hasAntigravityTOSViolation(auth)
}

func (m *Manager) couldServe(cfg *config.Config, auth *Auth, model string) bool {
	if model == "" {
		return true
	}
	asked := thinking.ParseSuffix(RewriteModelForAuth(model, auth)).ModelName
	upstream := thinking.ParseSuffix(m.applyOAuthModelAlias(auth, asked)).ModelName
	excluded := AntigravityExcludedModels(auth, cfg)
	if AntigravityModelExcluded(asked, excluded) || AntigravityModelExcluded(upstream, excluded) {
		return false
	}
	switch provider := canonicalSchedulingProvider(auth.Provider); {
	case provider == "codex" && auth.AuthKind() != AuthKindAPIKey:
		return isListed(upstream, CodexModelsForPlan(auth.Attributes["plan_type"],
			registry.GetCodexProModels, registry.GetCodexPlusModels, registry.GetCodexTeamModels, registry.GetCodexFreeModels))
	case provider == "antigravity" && isBareGeminiFamily(upstream):
		return true
	default:
		return registry.LookupStaticModelInfoByChannel(upstream, provider) != nil
	}
}

func isListed(model string, models []*registry.ModelInfo) bool {
	return slices.ContainsFunc(models, func(listed *registry.ModelInfo) bool { return strings.EqualFold(listed.ID, model) })
}

func isBareGeminiFamily(model string) bool {
	return slices.ContainsFunc(registry.GetAntigravityModels(), func(listed *registry.ModelInfo) bool {
		family, _, ok := antigravitycatalog.BareGeminiFamilyID(listed.ID)
		return ok && strings.EqualFold(family, model)
	})
}
