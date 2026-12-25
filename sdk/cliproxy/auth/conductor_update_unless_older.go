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
	if m == nil || auth == nil || auth.ID == "" {
		return nil, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, errMutation
	}
	defer releaseMutation()
	if current, ok := m.GetByID(auth.ID); ok && auth.OlderThan(current) {
		return current, nil
	}
	committed, didCommit, persistCooldown, err := m.updateInternalLocked(ctx, nil, auth, updateModeReplace)
	releaseMutation()
	if err == nil && didCommit && committed != nil {
		m.finishAuthUpdate(ctx, committed, persistCooldown)
	}
	return committed, err
}
