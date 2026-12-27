package auth

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

const bareGoogleRefusal = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`

func TestGoogleThrottleBackoffIsBoundedPerVariant(t *testing.T) {
	now := time.Now()
	login := &Auth{ID: "test", Provider: "antigravity"}
	high := Result{Provider: login.Provider, Model: "gemini-4-neon-high", Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}}
	other := Result{Provider: login.Provider, Model: "gemini-4-neon-xhigh", Success: true}
	for i, seconds := range []int{1, 2, 4, 8, 16, 30, 30, 30, 30, 30, 30, 30} {
		ApplyCredentialResult(login, high, now, CredentialResultPolicy{})
		open := now.Add(time.Duration(seconds) * time.Second)
		ApplyCredentialResult(login, other, now.Add(time.Millisecond), CredentialResultPolicy{})
		ApplyCredentialResult(login, high, now.Add(2*time.Millisecond), CredentialResultPolicy{})
		state := login.ModelStates[high.Model]
		if !state.NextRetryAfter.Equal(open) || !state.Quota.NextRecoverAt.Equal(open) || state.Quota.BackoffLevel != min(i+1, 5) {
			t.Fatalf("round %d got %s at level %d, want %ds at level %d", i+1, state.NextRetryAfter.Sub(now), state.Quota.BackoffLevel, seconds, min(i+1, 5))
		}
		now = open
	}
	ApplyCredentialResult(login, Result{Provider: login.Provider, Model: high.Model, Success: true}, now, CredentialResultPolicy{})
	ApplyCredentialResult(login, high, now, CredentialResultPolicy{})
	if state := login.ModelStates[high.Model]; state.Quota.BackoffLevel != 1 || !state.NextRetryAfter.Equal(now.Add(time.Second)) {
		t.Fatalf("first refusal after recovery got %+v", state.Quota)
	}
}

func TestGoogleThrottleDoesNotShortenOtherCooldowns(t *testing.T) {
	info := func(reason, extra string) string {
		return fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q,"metadata":{%s}}]}}`, reason, extra)
	}
	hint := 3 * time.Minute
	now := time.Now().UTC()
	reset := info("RATE_LIMIT_EXCEEDED", fmt.Sprintf(`"quotaResetTimeStamp":%q`, now.Add(5*time.Minute).Format(time.RFC3339Nano)))
	for _, tc := range []struct {
		name, provider, body string
		retry                *time.Duration
		want                 time.Duration
	}{
		{"bare", "antigravity", bareGoogleRefusal, nil, 30 * time.Second},
		{"empty", "antigravity", "", nil, 128 * time.Second},
		{"truncated", "antigravity", bareGoogleRefusal[:len(bareGoogleRefusal)-1], nil, 128 * time.Second},
		{"not JSON", "antigravity", "RESOURCE_EXHAUSTED", nil, 128 * time.Second},
		{"no status", "antigravity", `{"error":{"code":429}}`, nil, 128 * time.Second},
		{"other status", "antigravity", `{"error":{"status":"UNAVAILABLE"}}`, nil, 128 * time.Second},
		{"list", "antigravity", `[{},{"response":` + bareGoogleRefusal + `}]`, nil, 30 * time.Second},
		{"top level", "antigravity", `{"status":"RESOURCE_EXHAUSTED"}`, nil, 30 * time.Second},
		{"quota failure", "antigravity", `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[]}]}}`, nil, 128 * time.Second},
		{"quota message", "antigravity", `{"error":{"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted"}}`, nil, 128 * time.Second},
		{"current quota", "antigravity", `{"error":{"status":"RESOURCE_EXHAUSTED","message":"You exceeded your current quota."}}`, nil, 128 * time.Second},
		{"billing", "antigravity", info("USER_SPEND_CAP_EXHAUSTED", ""), nil, 128 * time.Second},
		{"rate", "antigravity", info("RATE_LIMIT_EXCEEDED", ""), nil, 30 * time.Second},
		{"quota", "antigravity", info("QUOTA_EXHAUSTED", ""), nil, 128 * time.Second},
		{"endpoint", "antigravity", info("QUOTA_ENDPOINT_EXHAUSTED", ""), nil, 128 * time.Second},
		{"product", "antigravity", info("QUOTA_PRODUCT_EXHAUSTED", ""), nil, 128 * time.Second},
		{"recipe", "antigravity", info("QUOTA_RECIPE_EXHAUSTED", ""), nil, 128 * time.Second},
		{"capacity", "antigravity", info("MODEL_CAPACITY_EXHAUSTED", ""), nil, 128 * time.Second},
		{"retry header", "antigravity", bareGoogleRefusal, &hint, hint},
		{"reset", "antigravity", info("RATE_LIMIT_EXCEEDED", `"quotaResetDelay":"180s"`), &hint, hint},
		{"reset in body", "antigravity", info("RATE_LIMIT_EXCEEDED", `"quotaResetDelay":"180s"`), nil, 128 * time.Second},
		{"timestamp", "antigravity", reset, nil, 5 * time.Minute},
		{"timestamp and retry header", "antigravity", reset, &hint, hint},
		{"timestamp from another provider", "gemini", reset, nil, 128 * time.Second},
		{"past timestamp", "antigravity", info("RATE_LIMIT_EXCEEDED", `"quotaResetTimeStamp":"2020-06-10T05:45:00.123Z"`), nil, 128 * time.Second},
		{"retry in body", "antigravity", `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"180s"}]}}`, nil, 128 * time.Second},
		{"reset later in list", "antigravity", `[` + bareGoogleRefusal + `,{"response":` + info("RATE_LIMIT_EXCEEDED", `"quota_reset_delay":"180s"`) + `}]`, nil, 128 * time.Second},
		{"top level retry", "antigravity", `{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"180s"}]}`, nil, 128 * time.Second},
		{"Claude", "claude", bareGoogleRefusal, nil, 128 * time.Second},
		{"Codex", "codex", bareGoogleRefusal, nil, 128 * time.Second},
		{"Gemini", "gemini", bareGoogleRefusal, nil, 128 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			login := &Auth{ID: "test", Provider: tc.provider, ModelStates: map[string]*ModelState{"model": {Quota: QuotaState{BackoffLevel: 7}}}}
			failure := Result{Provider: tc.provider, Model: "model", Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: tc.body}, RetryAfter: tc.retry}
			ApplyCredentialResult(login, failure, now, CredentialResultPolicy{})
			state := login.ModelStates["model"]
			if got := state.NextRetryAfter.Sub(now); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			failure.Error.Message = bareGoogleRefusal
			failure.RetryAfter = nil
			ApplyCredentialResult(login, failure, now.Add(time.Second), CredentialResultPolicy{})
			if got := state.NextRetryAfter.Sub(now); got != tc.want {
				t.Fatalf("late refusal changed the deadline to %s, want %s", got, tc.want)
			}
		})
	}
}
