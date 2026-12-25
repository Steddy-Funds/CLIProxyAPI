package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestWhyNoLoginNamesOnlyWhatIsTrueOfEveryLogin(t *testing.T) {
	const asked, next, bare = "gpt-why-asked", "gpt-why-next", "auth_unavailable: no auth available"
	type loginState struct {
		says                *Error
		opens               time.Duration
		disabled            bool
		refused             bool
		sharesOneLimit      bool
		nextFailedLongSince bool
	}
	usedUp := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"}
	tooManyForNow := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "slow down"}
	broken := &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}
	for name, state := range map[string]struct {
		logins        []loginState
		opensIn       time.Duration
		pinnedToFirst bool
		keepsOld      bool
	}{
		"the first of two to open":                               {logins: []loginState{{says: usedUp, opens: 5 * time.Hour}, {says: usedUp, opens: 2 * time.Hour}}, opensIn: 2 * time.Hour},
		"one more is switched off":                               {logins: []loginState{{says: usedUp, opens: 3 * time.Hour}, {disabled: true}}, opensIn: 3 * time.Hour},
		"one more had an error":                                  {logins: []loginState{{says: usedUp, opens: 3 * time.Hour}, {says: broken, opens: time.Hour}}, keepsOld: true},
		"a 429 that doesn't say the limit is up":                 {logins: []loginState{{says: tooManyForNow, opens: time.Hour}}, keepsOld: true},
		"the call may only use the refused one of two":           {logins: []loginState{{refused: true}, {}}, pinnedToFirst: true, keepsOld: true},
		"one limit for all models, and an old error on the next": {logins: []loginState{{says: usedUp, opens: 3 * time.Hour, sharesOneLimit: true, nextFailedLongSince: true}}, opensIn: 3 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, asked, next)
			loginID := func(i int) string { return strings.ReplaceAll(t.Name(), "/", "-") + string(rune('a'+i)) }
			for i, login := range state.logins {
				id := loginID(i)
				status := StatusActive
				if login.disabled {
					status = StatusDisabled
				}
				auth := &Auth{ID: id, Provider: "codex", Status: status, Disabled: login.disabled, Metadata: map[string]any{"email": "one@example.com"}}
				if login.refused {
					refuseSignIn(auth)
				}
				if login.nextFailedLongSince {
					auth.ModelStates = map[string]*ModelState{next: {Status: StatusError, LastError: broken, NextRetryAfter: time.Now().Add(-time.Hour)}}
				}
				test.add(auth, asked, next)
				if login.says == nil {
					continue
				}
				reportedOn := []string{asked, next}
				if login.sharesOneLimit {
					reportedOn = []string{asked}
				}
				for _, model := range reportedOn {
					test.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: &login.opens, Error: login.says, CredentialScope: login.sharesOneLimit})
				}
			}
			opts := cliproxyexecutor.Options{}
			if state.pinnedToFirst {
				opts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: loginID(0)}
			}
			_, err := test.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: asked}, opts)
			test.wantCalls()
			unavailable, ok := errors.AsType[*Error](err)
			if !ok || unavailable.Code != "auth_unavailable" {
				t.Fatalf("the code is kept: %v", err)
			}
			explained, ok := errors.AsType[*NoLogin](err)
			if state.keepsOld {
				if ok || !strings.HasPrefix(err.Error(), bare) {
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

func TestWhyNoLoginLeavesTheAnswerOfAHomeGatewayAlone(t *testing.T) {
	const model = "gpt-why-home"
	test := newModelRouteTest(t, model)
	login := &Auth{ID: "why-home", Provider: "codex", Metadata: map[string]any{"email": "one@example.com"}}
	refuseSignIn(login)
	test.add(login, model)
	bare := &Error{Code: "auth_unavailable", Message: "no auth available"}
	for _, home := range []bool{false, true} {
		test.cfg.Home.Enabled = home
		test.manager.SetConfig(test.cfg)
		err := test.manager.whyNoLogin(context.Background(), bare, stepsOf([]string{"codex"}, model), cliproxyexecutor.Options{})
		if _, explained := errors.AsType[*NoLogin](err); explained == home {
			t.Errorf("Home %t: %v", home, err)
		}
	}
}

func TestOnlyAUsedUpLimitExplainsAFailedCall(t *testing.T) {
	const model = "gpt-why-failed"
	quota := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"}
	slowDown := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "slow down"}
	unavailable := &Error{Code: "auth_unavailable", Message: "no auth available"}
	for name, state := range map[string]struct {
		loginSaid            *Error
		callSaid             error
		home, notAskedBefore bool
		usedUp               bool
	}{
		"the limit is used up":                    {loginSaid: quota, callSaid: quota, usedUp: true},
		"no login is left, and nobody looked why": {loginSaid: quota, callSaid: unavailable, notAskedBefore: true, usedUp: true},
		"no login is left, and it's known why":    {loginSaid: quota, callSaid: unavailable},
		"a short pause":                           {loginSaid: slowDown, callSaid: slowDown},
		"another error":                           {loginSaid: quota, callSaid: &Error{HTTPStatus: http.StatusBadRequest, Message: "bad request"}},
		"the call itself is stopped":              {loginSaid: quota, callSaid: wrapRequestStopError(quota)},
		"a Home gateway":                          {loginSaid: quota, callSaid: quota, home: true},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, model)
			id, opens := strings.ReplaceAll(t.Name(), "/", "-"), time.Hour
			test.add(&Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"email": "one@example.com"}}, model)
			test.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: model, RetryAfter: &opens, Error: state.loginSaid})
			test.cfg.Home.Enabled = state.home
			test.manager.SetConfig(test.cfg)
			why := test.manager.whyTheCallFailed
			if state.notAskedBefore {
				why = test.manager.usedUpOr
			}
			reporting := View{}.ReportingFailures(func(error, time.Time) {})
			err := why(context.Background(), reporting, state.callSaid, stepsOf([]string{"codex"}, model), cliproxyexecutor.Options{})
			if _, explained := errors.AsType[*NoLogin](err); explained != state.usedUp {
				t.Errorf("%v", err)
			}
		})
	}
}

type listeningBudget struct{ heard []string }

func (b *listeningBudget) Admit(key, _ string, _ []string, _ time.Time) (View, *BudgetDenied) {
	return View{}.ReportingFailures(func(err error, _ time.Time) {
		explained, _ := errors.AsType[*NoLogin](err)
		b.heard = append(b.heard, fmt.Sprintf("%s usedUp=%t", key, explained != nil && explained.usedUp))
	}), nil
}

func (b *listeningBudget) Release(view View) { view.End() }

func (b *listeningBudget) HoldsInForce(string, time.Time) bool { return false }

func TestAFailedStreamIsReportedOnceUnderTheKeyWhoseTurnItIs(t *testing.T) {
	const asked, next = "gpt-stream-asked", "gpt-stream-next"
	quota := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "quota exceeded"}
	for name, state := range map[string]struct {
		route             []string
		models            []string
		failsAtOnce       bool
		failsAfterOutput  bool
		nextTurnBy, heard string
	}{
		"the first chunk is the error":            {models: []string{asked}, failsAtOnce: true, heard: "first usedUp=true"},
		"the first chunk is the error on a route": {route: []string{next}, models: []string{asked, next}, failsAtOnce: true, heard: "first usedUp=true"},
		"after some output":                       {models: []string{asked}, failsAfterOutput: true, heard: "first usedUp=true"},
		"after some output on a route":            {route: []string{next}, models: []string{asked}, failsAfterOutput: true, heard: "first usedUp=true"},
		"in the next turn, by another key":        {models: []string{asked}, failsAfterOutput: true, nextTurnBy: "second", heard: "second usedUp=true"},
		"it doesn't fail":                         {models: []string{asked}},
	} {
		t.Run(name, func(t *testing.T) {
			source := "a-model-nobody-asks-for"
			if len(state.route) > 0 {
				source = asked
			}
			test, budget := newModelRouteTest(t, source, append(state.route, "another-model-nobody-asks-for")...), &listeningBudget{}
			test.manager.SetKeyBudget(budget)
			id := strings.ReplaceAll(t.Name(), "/", "-")
			test.add(&Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"email": "one@example.com"}}, state.models...)
			if state.failsAtOnce {
				test.fail[id] = quota
			}
			if state.failsAfterOutput {
				test.afterOutput = quota
			}
			ctx, cancel := context.WithCancel(WithBudgetKey(context.Background(), "first"))
			defer cancel()
			ctx, turn := WithBudgetTurn(ctx)
			turn.RunsOn(id)
			result, err := test.manager.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: asked}, cliproxyexecutor.Options{})
			if err != nil {
				t.Fatalf("the failure is told in the stream: %v", err)
			}
			if state.nextTurnBy != "" {
				if err = test.manager.AdmitNextTurn(WithBudgetKey(ctx, state.nextTurnBy), turn); err != nil {
					t.Fatal(err)
				}
			}
			var last error
			for chunk := range result.Chunks {
				last = chunk.Err
			}
			if fails := state.failsAtOnce || state.failsAfterOutput; fails != (last != nil) {
				t.Errorf("the client is told %v", last)
			}
			if _, explained := errors.AsType[*NoLogin](last); explained {
				t.Errorf("the client's error is another one: %v", last)
			}
			if heard := strings.Join(budget.heard, ", "); heard != state.heard {
				t.Errorf("the budget hears %q, want %q", heard, state.heard)
			}
		})
	}
}

func refuseSignIn(auth *Auth) {
	auth.Status, auth.Unavailable = StatusError, true
	auth.LastError = &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "sign in again"}
}
