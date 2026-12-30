package auth

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"golang.org/x/net/http2"
)

func TestClientHangingUpOnAnErrorEventKeepsTheGatewaysCooldownRules(t *testing.T) {
	const model = "gemini-4-neon-high"
	for name, tc := range map[string]struct {
		refusal  error
		cooldown time.Duration
	}{
		"bare Google refusal pauses nobody":         {&Error{HTTPStatus: http.StatusTooManyRequests, Message: bareGoogleRefusal}, 0},
		"stream reset benches no login":             {upstreamStreamReset(http2.ErrCodeProtocol), 0},
		"unavailable upstream starts the 2s ladder": {&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"}, 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withQuotaCooldownEnabled(t)
				previous := transientErrorCooldownSeconds.Swap(0)
				t.Cleanup(func() { transientErrorCooldownSeconds.Store(previous) })
				hook := &issue9403ResultHook{authID: "login", results: make(chan Result, 2)}
				m := NewManager(nil, &FillFirstSelector{}, hook)
				m.SetRetryConfig(0, 0, 0)
				hungUp := make(chan struct{})
				m.RegisterExecutor(scriptedFailoverExecutor{provider: "antigravity", stream: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					chunks := make(chan cliproxyexecutor.StreamChunk, 2)
					chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: error\ndata: {\"type\":\"error\"}\n\n"), PairedTerminalError: true}
					go func() {
						defer close(chunks)
						<-hungUp
						chunks <- cliproxyexecutor.StreamChunk{Err: tc.refusal}
					}()
					return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
				}})
				registerInFlightAuth(t, m, "login", "antigravity", model)

				ctx, hangUp := context.WithCancel(t.Context())
				defer hangUp()
				stream, err := m.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range stream.Chunks {
					if chunk.PairedTerminalError {
						hangUp()
					}
				}
				close(hungUp)
				synctest.Wait()

				if len(hook.results) != 1 {
					t.Fatalf("recorded %d results, want the one failure", len(hook.results))
				}
				if result := <-hook.results; result.Success {
					t.Fatal("recorded a success")
				}
				login, _ := m.GetByID("login")
				var cooldown time.Duration
				if state := login.ModelStates[model]; state != nil && !state.NextRetryAfter.IsZero() {
					cooldown = time.Until(state.NextRetryAfter)
				}
				if cooldown != tc.cooldown {
					t.Errorf("login cools for %s, want %s", cooldown, tc.cooldown)
				}
			})
		})
	}
}
