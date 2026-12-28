package auth

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type transientProbe struct {
	claimed atomic.Bool
	done    chan struct{}
}

func (m *Manager) shouldProbeLastLoginLocked(ctx context.Context, auth *Auth, result Result, model string, now time.Time, policy CredentialResultPolicy) bool {
	if result.Success || model == "" || policy.DisableCooling || policy.TransientErrorCooldownSeconds != 0 ||
		!isTransientCooldownStatus(statusCodeFromResult(result.Error)) || isForceCooldownError(result.Error) ||
		(result.RetryAfter != nil && *result.RetryAfter > 0) {
		return false
	}
	if state := existingModelState(auth, model); state != nil && state.transientProbe != nil && now.Sub(state.UpdatedAt) < transientErrorCooldown {
		return false
	}
	route := strings.TrimSpace(result.RouteModel)
	if route == "" {
		route = model
	}
	providers := routeProvidersFromContext(ctx)
	if len(providers) == 0 {
		providers = []string{executorKeyFromAuth(auth)}
	}
	pool := m.inspectPoolAvailabilityLocked(ctx, providers, route, result.Options, now, map[string]struct{}{auth.ID: {}}, true)
	return pool.hasUnblocked && !pool.hasOtherUnblocked
}

func (m *Manager) pickForExecution(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, func(), error) {
	for {
		auth, executor, provider, err := m.pickNextMixedWithLazyDiscovery(ctx, providers, model, opts, tried)
		if err != nil || auth == nil || len(auth.ModelStates) == 0 {
			return auth, executor, provider, nil, err
		}
		key := m.selectionModelForAuth(auth, model)
		state := existingModelState(auth, key)
		if state == nil || state.transientProbe == nil || time.Since(state.UpdatedAt) >= transientErrorCooldown {
			return auth, executor, provider, nil, nil
		}
		probe := state.transientProbe
		if probe.claimed.CompareAndSwap(false, true) {
			return auth, executor, provider, func() { close(probe.done) }, nil
		}
		select {
		case <-probe.done:
			m.mu.RLock()
			current := existingModelState(m.auths[auth.ID], key)
			unchanged := current != nil && current.transientProbe == probe
			m.mu.RUnlock()
			if unchanged {
				return auth, executor, provider, nil, nil
			}
			continue
		default:
		}
		_, _, maxWait := m.retrySettings()
		if session := continuitySessionFromContext(ctx); session != nil && !session.deadline.IsZero() {
			maxWait = min(maxWait, time.Until(session.deadline))
		}
		if errWait := waitForLogin(ctx, realContinuityClock{ready: probe.done}, maxWait); errWait != nil {
			return nil, nil, "", nil, errWait
		}
		select {
		case <-probe.done:
			continue
		default:
			return nil, nil, "", nil, newAuthUnavailableError(time.Time{}, time.Now())
		}
	}
}
