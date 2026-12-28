package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestPoolResetKeepsTheProvidersTimeAndStillCountsDownTheWait(t *testing.T) {
	resetsAt := time.Unix(1798370000, 0)
	raw := `{"error":{"type":"usage_limit_reached","resets_at":1798370000,"resets_in_seconds":30}}`
	for _, deadline := range []time.Time{resetsAt, resetsAt.Add(400 * time.Millisecond)} {
		got := rewritePoolCooldownResetBody(raw, deadline, resetsAt.Add(2*time.Second))
		if at, in := ojson.Get(got, "error.resets_at").Int(), ojson.Get(got, "error.resets_in_seconds").Int(); at != resetsAt.Unix() || in != 0 {
			t.Errorf("pool deadline %s after the reset: %s", deadline.Sub(resetsAt), got)
		}
	}
}

func TestBareGoogleRefusalMidStreamTakesNoCooldownFromAnotherLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "gemini-4-neon-high"
		withQuotaCooldownEnabled(t)
		m := NewManager(nil, &FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(scriptedFailoverExecutor{provider: "antigravity", stream: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			chunks := make(chan cliproxyexecutor.StreamChunk, 2)
			chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("partial")}
			chunks <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}}
			close(chunks)
			return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
		}})
		registerInFlightAuth(t, m, "refused", "antigravity", model)
		registerInFlightAuth(t, m, "used-up", "antigravity", model)
		hour := time.Hour
		m.MarkResult(t.Context(), Result{AuthID: "used-up", Provider: "antigravity", Model: model, RetryAfter: &hour, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"}})

		stream, err := m.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if err != nil {
			t.Fatal(err)
		}
		var refusal error
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				refusal = chunk.Err
			}
		}
		if statusCodeFromError(refusal) != http.StatusTooManyRequests {
			t.Fatalf("want the refusal, got %v", refusal)
		}
		if wait := retryAfterFromError(refusal); wait != nil {
			t.Errorf("told to wait %s while the refused login can serve", *wait)
		}
		var cooldown interface{ IsModelCooldown() bool }
		if errors.As(refusal, &cooldown) && cooldown.IsModelCooldown() {
			t.Errorf("refusal marked as a model cooldown: %T", refusal)
		}
	})
}
