package auth

import "context"

func (a *Auth) OlderThan(current *Auth) bool {
	if a == nil || current == nil {
		return false
	}
	if a.RegistrationEpoch > 0 && a.RegistrationEpoch < current.RegistrationEpoch {
		return true
	}
	return a.Generation > 0 && a.Generation < current.Generation
}

func (m *Manager) UpdateUnlessOlder(ctx context.Context, auth *Auth) (*Auth, error) {
	return m.updateInternal(ctx, nil, auth, updateModeReplaceUnlessOlder)
}
