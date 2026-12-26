package auth

import (
	"context"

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
	quotaIsUsedUp, modelIsFull := false, false
	antigravity.VisitGoogleRPCErrorInfo([]byte(refusal.Message), func(info antigravity.GoogleRPCErrorInfo) {
		switch info.Reason {
		case "QUOTA_EXHAUSTED", "QUOTA_ENDPOINT_EXHAUSTED", "QUOTA_PRODUCT_EXHAUSTED", "QUOTA_RECIPE_EXHAUSTED":
			quotaIsUsedUp = true
		case "MODEL_CAPACITY_EXHAUSTED":
			modelIsFull = true
		}
	})
	return quotaIsUsedUp && !modelIsFull
}

func googleNamesItsReset(refusal *Error) bool {
	for _, detail := range ojson.Get(refusal.Message, "error.details").Array() {
		if detail.Get("metadata.quotaResetDelay").String() != "" || detail.Get("retryDelay").String() != "" {
			return true
		}
	}
	return false
}
