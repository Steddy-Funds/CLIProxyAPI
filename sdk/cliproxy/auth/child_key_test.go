package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestAChildKeysRefusalOnEveryPath(t *testing.T) {
	const spent = "Thread budget: this thread is stopped after $20.13. It goes on when its budget is raised or its due date is moved."
	for _, refusal := range []struct {
		denied                           *ChildKeyDenied
		status                           int
		code, message, errorType, onCode string
	}{
		{NewChildKeySpent(20.131, 20, false), http.StatusTooManyRequests, "child_key_spent", spent, "rate_limit_error", "usage_limit_reached"},
		{NewChildKeyEnded(), http.StatusUnauthorized, "child_key_ended", "Thread key: this thread's key has ended", "authentication_error", "authentication_error"},
		{NewChildKeyUnknown(), http.StatusUnauthorized, "child_key_unknown", "Thread key: the gateway doesn't know this thread's key", "authentication_error", "authentication_error"},
		{NewChildKeyNotAllowed(), http.StatusForbidden, "child_key_not_allowed", "Thread key: a thread's key can't be used for this", "permission_error", "permission_error"},
	} {
		retryAfter, shownByCodex := "", ""
		if refusal.status == http.StatusTooManyRequests {
			retryAfter, shownByCodex = "61", spent
		}
		wrapped := fmt.Errorf("on the way out: %w", refusal.denied)
		for _, path := range []struct{ url, envelope, errorType, shownByCodex string }{
			{"/v1/chat/completions", "", refusal.errorType, ""},
			{"/v1/messages", "error", refusal.errorType, ""},
			{"/v1/responses", "", refusal.onCode, shownByCodex},
			{"/backend-api/codex/responses", "", refusal.onCode, shownByCodex},
		} {
			answer := httptest.NewRecorder()
			if _, written := WriteGatewayRefusal(answer, httptest.NewRequest(http.MethodPost, path.url, nil), wrapped); !written {
				t.Fatalf("%s on %s isn't written", refusal.code, path.url)
			}
			envelope := ""
			if path.envelope != "" {
				envelope = `"type":"` + path.envelope + `",`
			}
			want := fmt.Sprintf(`{%s"error":{"type":%q,"code":%q,"message":%q}}`, envelope, path.errorType, refusal.code, refusal.message)
			if answer.Code != refusal.status || answer.Body.String() != want {
				t.Errorf("%s: %d %s, want %s", path.url, answer.Code, answer.Body, want)
			}
			for name, want := range map[string]string{"X-Should-Retry": "false", "Retry-After": retryAfter, "X-Codex-Promo-Message": path.shownByCodex, "Content-Type": "application/json"} {
				if got := answer.Header().Get(name); got != want {
					t.Errorf("%s on %s: %s is %q, want %q", refusal.code, path.url, name, got, want)
				}
			}
		}
		raw, refused := GatewayRefusalFrame(wrapped)
		frame := ojson.ParseBytes(raw)
		if !refused || frame.Get("type").String() != "error" || int(frame.Get("status").Int()) != refusal.status ||
			frame.Get("error.type").String() != refusal.onCode || frame.Get("error.code").String() != refusal.code || frame.Get("error.message").String() != refusal.message ||
			frame.Get("headers.Retry-After").String() != retryAfter || frame.Get("headers.X-Codex-Promo-Message").String() != shownByCodex {
			t.Errorf("the frame: %s", raw)
		}
		if !IsRequestStopError(wrapped) || modelRouteFallbackReason(wrapped) != "" {
			t.Errorf("%s goes on to another model", refusal.code)
		}
		if _, asTheParents := errors.AsType[*BudgetDenied](wrapped); asTheParents || strings.Contains(refusal.message, "Gateway budget") {
			t.Errorf("%s reads as the parent's refusal", refusal.code)
		}
	}
}

func TestAChildRefusedForItsRunningCallsSaysSo(t *testing.T) {
	const want = "Thread budget: this thread has used $19.80 of its $20.00, and its running calls may use the rest. It goes on when they are done, or when its budget is raised"
	if got := NewChildKeySpent(19.8, 20, true).Error(); got != want {
		t.Errorf("%q", got)
	}
}
