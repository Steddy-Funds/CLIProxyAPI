package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexIsToldWhenGoogleOpensOnlyInGooglesOwnWords(t *testing.T) {
	const (
		quota = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}`
		full  = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}`
		delay = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"20m0s"}}`
		retry = `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1200s"}`
		bare  = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"no","details":[%s]}}`
	)
	model := servedModel("antigravity")
	for name, says := range map[string]struct {
		body    string
		details []string
		opens   time.Duration
		told    bool
	}{
		"soon, by the quota's own delay":       {bare, []string{delay}, 20 * time.Minute, true},
		"soon, by the retry delay":             {bare, []string{quota, retry}, 20 * time.Minute, true},
		"soon, and Google names no time":       {bare, []string{quota}, 20 * time.Minute, false},
		"in hours":                             {bare, []string{quota}, 5 * time.Hour, true},
		"no time":                              {bare, []string{quota}, 0, false},
		"the model is full too":                {bare, []string{delay, full}, 5 * time.Hour, false},
		"a retry delay without a used-up word": {bare, []string{retry}, 5 * time.Hour, false},
		"soon, in a list":                      {"[" + bare + "]", []string{quota, retry}, 20 * time.Minute, true},
		"soon, in a response":                  {`{"response":` + bare + `}`, []string{delay}, 20 * time.Minute, true},
		"soon, in a response in a list":        {`[{"response":` + bare + `}]`, []string{delay}, 20 * time.Minute, true},
		"soon, in snake case":                  {bare, []string{strings.Replace(delay, "quotaResetDelay", "quota_reset_delay", 1)}, 20 * time.Minute, true},
		"soon, by a snake case retry delay":    {bare, []string{quota, strings.Replace(retry, "retryDelay", "retry_delay", 1)}, 20 * time.Minute, true},
		"soon, and the delay is no time":       {bare, []string{strings.Replace(delay, "20m0s", "later", 1)}, 20 * time.Minute, false},
		"soon, and the delay is zero":          {bare, []string{quota, strings.Replace(retry, "1200s", "0s", 1)}, 20 * time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			test := newModelRouteTest(t, model)
			id := strings.ReplaceAll(t.Name(), "/", "-")
			test.loginAs(id, "antigravity", func(auth *Auth) {
				auth.ModelStates = map[string]*ModelState{model: {Status: StatusActive, Quota: QuotaState{BackoffLevel: 3}}}
			})
			result := Result{AuthID: id, Provider: "antigravity", Model: model, Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Message:    fmt.Sprintf(says.body, strings.Join(says.details, ",")),
			}}
			if says.opens > 0 {
				result.RetryAfter = &says.opens
			}
			test.manager.MarkResult(context.Background(), result)
			_, err := test.manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			frame, told := GatewayRefusalFrame(err)
			if told != says.told {
				t.Fatalf("told %t: %v, %s", told, err, frame)
			}
			if left := ojson.GetBytes(frame, "error.resets_in_seconds").Int(); told && (left > int64(says.opens.Seconds()) || left < int64(says.opens.Seconds())-5) {
				t.Errorf("%s", frame)
			}
		})
	}
}
