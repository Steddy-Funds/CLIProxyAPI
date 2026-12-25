package cliproxy

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var claudeResetsBaseURL = "https://api.anthropic.com"

func (s *Service) keyBudgetRedeemDeps(budgets *keybudget.Budgets) keybudget.RedeemDeps {
	return keybudget.RedeemDeps{
		BaseURL: claudeResetsBaseURL,
		Login: func(authID string) (keybudget.RedeemableLogin, bool) {
			login, ok := s.coreManager.GetByID(authID)
			if !ok {
				return keybudget.RedeemableLogin{}, false
			}
			return keybudget.RedeemableLogin{
				Organization: claudeOrganizationOf(login),
				Do: func(ctx context.Context, req *http.Request) (*http.Response, error) {
					return s.coreManager.HttpRequest(ctx, login, req)
				},
			}, true
		},
		Enforcing: s.keyBudgetGate.Enforcing,
		ModeNow:   s.keyBudgetGate.ModeNow,
		Refilled: func(ctx context.Context, authID string, before time.Time) error {
			s.coreManager.ForgetQuotaReading(authID, before)
			_, _, err := s.coreManager.ResetQuota(ctx, authID)
			return err
		},
		Publish: func(levels []keybudget.LoginLevels) {
			budgets.SetLevels(levels)
			s.keyBudgetRates.Learn(levels)
			s.keyBudgetGate.SetLevels(levels)
		},
	}
}

func claudeOrganizationOf(login *coreauth.Auth) string {
	if stored, ok := login.Metadata["organization_uuid"].(string); ok && strings.TrimSpace(stored) != "" {
		return strings.TrimSpace(stored)
	}
	if stored := strings.TrimSpace(login.Attributes["organization_uuid"]); stored != "" {
		return stored
	}
	if tokens, ok := login.Storage.(*claude.ClaudeTokenStorage); ok && tokens != nil {
		return strings.TrimSpace(tokens.OrganizationUUID)
	}
	return ""
}
