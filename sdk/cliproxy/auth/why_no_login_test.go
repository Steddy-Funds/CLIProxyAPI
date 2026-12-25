package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestWhyNoLoginNamesOnlyWhatIsTrueOfEveryLogin(t *testing.T) {
	const asked, next, bare = "gpt-why-asked", "gpt-why-next", "auth_unavailable: no auth available"
	type loginState struct {
		says     *Error
		opens    time.Duration
		disabled bool
	}
	usedUp := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"}
	tooManyForNow := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "slow down"}
	broken := &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}
	for name, state := range map[string]struct {
		logins   []loginState
		opensIn  time.Duration
		keepsOld bool
	}{
		"the first of two to open":               {logins: []loginState{{says: usedUp, opens: 5 * time.Hour}, {says: usedUp, opens: 2 * time.Hour}}, opensIn: 2 * time.Hour},
		"one more is switched off":               {logins: []loginState{{says: usedUp, opens: 3 * time.Hour}, {disabled: true}}, opensIn: 3 * time.Hour},
		"one more had an error":                  {logins: []loginState{{says: usedUp, opens: 3 * time.Hour}, {says: broken, opens: time.Hour}}, keepsOld: true},
		"a 429 that doesn't say the limit is up": {logins: []loginState{{says: tooManyForNow, opens: time.Hour}}, keepsOld: true},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, asked, next)
			for i, login := range state.logins {
				id := strings.ReplaceAll(t.Name(), "/", "-") + string(rune('a'+i))
				status := StatusActive
				if login.disabled {
					status = StatusDisabled
				}
				test.add(&Auth{ID: id, Provider: "codex", Status: status, Disabled: login.disabled, Metadata: map[string]any{"email": "one@example.com"}}, asked, next)
				if login.says == nil {
					continue
				}
				for _, model := range []string{asked, next} {
					test.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: &login.opens, Error: login.says})
				}
			}
			_, err := test.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: asked}, cliproxyexecutor.Options{})
			test.wantCalls()
			unavailable, ok := errors.AsType[*Error](err)
			if !ok || unavailable.Code != "auth_unavailable" {
				t.Fatalf("the code is kept: %v", err)
			}
			explained, ok := errors.AsType[*NoLogin](err)
			if state.keepsOld {
				if ok || err.Error() != bare {
					t.Errorf("%v", err)
				}
				return
			}
			if !ok || !strings.HasPrefix(err.Error(), "auth_unavailable: Gateway: every Codex login has used up its limit: no auth available. Opens ") {
				t.Fatalf("%v", err)
			}
			if off := explained.opens.Sub(explained.now) - state.opensIn; off.Abs() > time.Minute {
				t.Errorf("opens %s from what the provider said: %v", off, err)
			}
		})
	}
}
