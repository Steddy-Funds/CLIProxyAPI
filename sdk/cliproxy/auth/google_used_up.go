package auth

import (
	"context"
	"net/http"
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

func isBareGoogleRefusal(provider string, result Result) bool {
	if result.Success || result.CredentialScope || result.RetryAfter != nil || statusCodeFromResult(result.Error) != http.StatusTooManyRequests || !isGoogleThrottle(provider, result.Error) {
		return false
	}
	for _, envelope := range googleErrorEnvelopes(result.Error.Message) {
		if strings.TrimSpace(envelope.Get("reason").Str) != "" || len(envelope.Get("details").Array()) != 0 {
			return false
		}
	}
	return true
}

func isGoogleThrottle(provider string, refusal *Error) bool {
	if !strings.EqualFold(strings.TrimSpace(provider), "antigravity") || refusal == nil || isForceCooldownError(refusal) {
		return false
	}
	resourceExhausted := false
	for _, envelope := range googleErrorEnvelopes(refusal.Message) {
		if strings.EqualFold(strings.TrimSpace(envelope.Get("status").Str), "RESOURCE_EXHAUSTED") {
			resourceExhausted = true
		}
		message := strings.ToLower(envelope.Get("message").Str)
		if strings.Contains(message, "exceeded your current quota") ||
			hasExplicitAntigravityQuotaPhrase(strings.ReplaceAll(message, "resource has been exhausted", "")) {
			return false
		}
		for _, detail := range envelope.Get("details").Array() {
			switch detail.Get("@type").Str {
			case "type.googleapis.com/google.rpc.QuotaFailure":
				return false
			case "type.googleapis.com/google.rpc.ErrorInfo":
				if antigravity.IsAntigravityHardBillingReason(detail.Get("reason").Str) {
					return false
				}
			}
			if googleDetailNamesReset(detail, time.Time{}) {
				return false
			}
		}
	}
	if !resourceExhausted || errorBodyHasPositiveQuotaClassification(refusal) || hasAntigravityHardQuotaMessageText(refusal.Message) {
		return false
	}
	quotaIsUsedUp, modelIsFull := googleExhaustion(refusal)
	return !quotaIsUsedUp && !modelIsFull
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

func googleErrorEnvelopes(body string) []ojson.Result {
	if !ojson.Valid(body) {
		return nil
	}
	var envelopes []ojson.Result
	for _, entry := range ojson.Parse(body).Array() {
		for _, envelope := range [...]ojson.Result{entry, entry.Get("error"), entry.Get("response.error")} {
			if envelope.IsObject() {
				envelopes = append(envelopes, envelope)
			}
		}
	}
	return envelopes
}

func googleResetTimestamp(detail ojson.Result) time.Time {
	if detail.Get("@type").Str != "type.googleapis.com/google.rpc.ErrorInfo" {
		return time.Time{}
	}
	stamp := strings.TrimSpace(detail.Get("metadata.quotaResetTimeStamp").Str)
	if stamp == "" {
		return time.Time{}
	}
	reset, _ := time.Parse(time.RFC3339Nano, stamp)
	return reset
}

func googleAttemptReset(err error) *time.Duration {
	if statusCodeFromError(err) != http.StatusTooManyRequests || !isAntigravityProvider(attemptProviderFromError(err)) {
		return nil
	}
	return googleResetDelay(&Error{Message: extractErrorBody(err)}, time.Now())
}

func googleResetDelay(refusal *Error, now time.Time) *time.Duration {
	if refusal == nil {
		return nil
	}
	for _, envelope := range googleErrorEnvelopes(refusal.Message) {
		for _, detail := range envelope.Get("details").Array() {
			if reset := googleResetTimestamp(detail); reset.After(now) {
				delay := reset.Sub(now)
				return &delay
			}
		}
	}
	return nil
}

func googleDetailNamesReset(detail ojson.Result, received time.Time) bool {
	var fields []string
	switch detail.Get("@type").Str {
	case "type.googleapis.com/google.rpc.RetryInfo":
		fields = []string{"retryDelay", "retry_delay"}
	case "type.googleapis.com/google.rpc.ErrorInfo":
		if reset := googleResetTimestamp(detail); reset.After(received) {
			return true
		}
		fields = []string{"metadata.quotaResetDelay", "metadata.quota_reset_delay"}
	}
	for _, field := range fields {
		if delay, err := time.ParseDuration(strings.ToLower(strings.TrimSpace(detail.Get(field).Str))); err == nil && delay > 0 {
			return true
		}
	}
	return false
}

func googleNamesItsReset(refusal *Error, received time.Time) bool {
	for _, envelope := range googleErrorEnvelopes(refusal.Message) {
		for _, detail := range envelope.Get("details").Array() {
			if googleDetailNamesReset(detail, received) {
				return true
			}
		}
	}
	return false
}
