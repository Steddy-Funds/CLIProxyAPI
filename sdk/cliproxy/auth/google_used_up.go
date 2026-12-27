package auth

import (
	"context"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func googleVariantFor(ctx context.Context, auth *Auth, routeModel, model string, opts cliproxyexecutor.Options, cfg *config.Config) string {
	if canonicalSchedulingProvider(auth.Provider) != "antigravity" || len(auth.ModelStates) == 0 {
		return ""
	}
	if atTheEffortAsked := antigravityRequestedTargetModel(ctx, auth, routeModel, model, opts, cfg); atTheEffortAsked != "" {
		return atTheEffortAsked
	}
	return SelectAntigravityModel(ctx, auth, thinking.ParseSuffix(model).ModelName, "", cfg).ID
}

func googleSaysItIsUsedUp(refusal *Error) bool {
	quotaIsUsedUp, modelIsFull := googleExhaustion(refusal)
	return quotaIsUsedUp && !modelIsFull
}

const googleThrottleMax = 30 * time.Second

func isGoogleThrottle(provider string, refusal *Error) bool {
	if !strings.EqualFold(strings.TrimSpace(provider), "antigravity") || refusal == nil || isForceCooldownError(refusal) {
		return false
	}
	quotaIsUsedUp, modelIsFull := googleExhaustion(refusal)
	return !quotaIsUsedUp && !modelIsFull && !googleNamesItsReset(refusal) &&
		!errorBodyHasPositiveQuotaClassification(refusal) && !hasAntigravityHardQuotaMessageText(refusal.Message)
}

func googleExhaustion(refusal *Error) (quotaIsUsedUp, modelIsFull bool) {
	antigravity.VisitGoogleRPCErrorInfo([]byte(refusal.Message), func(info antigravity.GoogleRPCErrorInfo) {
		switch info.Reason {
		case "QUOTA_EXHAUSTED", "QUOTA_ENDPOINT_EXHAUSTED", "QUOTA_PRODUCT_EXHAUSTED", "QUOTA_RECIPE_EXHAUSTED":
			quotaIsUsedUp = true
		case "MODEL_CAPACITY_EXHAUSTED":
			modelIsFull = true
		}
	})
	return quotaIsUsedUp, modelIsFull
}

func googleNamesItsReset(refusal *Error) bool {
	delayFields := map[string][]string{
		"type.googleapis.com/google.rpc.RetryInfo": {"retryDelay", "retry_delay"},
		"type.googleapis.com/google.rpc.ErrorInfo": {"metadata.quotaResetDelay", "metadata.quota_reset_delay"},
	}
	for _, details := range ojson.GetMany(refusal.Message, "error.details", "response.error.details", "0.error.details", "0.response.error.details") {
		for _, detail := range details.Array() {
			for _, field := range delayFields[detail.Get("@type").String()] {
				if delay, err := time.ParseDuration(detail.Get(field).String()); err == nil && delay > 0 {
					return true
				}
			}
		}
	}
	return false
}
