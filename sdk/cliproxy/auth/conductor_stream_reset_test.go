package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"golang.org/x/net/http2"
)

const liveStreamReset = `Post "https://chatgpt.com/backend-api/codex/responses": stream error: stream ID 1; PROTOCOL_ERROR; received from peer`

func upstreamStreamReset(code http2.ErrCode) error {
	return &url.Error{
		Op:  "Post",
		URL: "https://chatgpt.com/backend-api/codex/responses",
		Err: http2.StreamError{StreamID: 1, Code: code, Cause: errors.New("received from peer")},
	}
}

func TestUpstreamStreamResetIsATransportFault(t *testing.T) {
	if got := upstreamStreamReset(http2.ErrCodeProtocol).Error(); got != liveStreamReset {
		t.Fatalf("reset reads %q, want the live text", got)
	}
	for _, err := range []error{
		errors.New(liveStreamReset),
		upstreamStreamReset(http2.ErrCodeInternal),
		upstreamStreamReset(http2.ErrCodeRefusedStream),
		upstreamStreamReset(http2.ErrCode(0x1f)),
	} {
		if !isTransientTransportError(err) || !isTransientTransportResultError(&Error{Message: err.Error()}) {
			t.Errorf("not a transport fault: %v", err)
		}
	}
	for _, err := range []error{
		errors.New("stream error: stream disconnected before completion: stream closed before response.completed"),
		errors.New("stream error: stream ID 1; PROTOCOL_ERROR"),
		errors.New("received from peer"),
		&Error{HTTPStatus: http.StatusRequestTimeout, Message: "stream error: stream disconnected before completion: stream closed before response.completed"},
		&Error{HTTPStatus: http.StatusBadGateway, Message: liveStreamReset},
	} {
		if isTransientTransportError(err) {
			t.Errorf("taken for a transport fault: %v", err)
		}
	}
}

func TestUpstreamStreamResetRetriesTheCallAndBenchesNoLogin(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "execute", true: "stream"}[streaming], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int32
				failFirst := func() error {
					if attempts.Add(1) == 1 {
						return upstreamStreamReset(http2.ErrCodeProtocol)
					}
					return nil
				}
				m := lastLoginManager(t, scriptedFailoverExecutor{
					execute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
						return cliproxyexecutor.Response{}, failFirst()
					},
					stream: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						if err := failFirst(); err != nil {
							return nil, err
						}
						return successStreamResult(), nil
					},
				})
				start := time.Now()
				if streaming {
					stream, err := m.ExecuteStream(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: lastLoginModel}, cliproxyexecutor.Options{Stream: true})
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range stream.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else if err := executeLastLogin(t.Context(), m); err != nil {
					t.Fatal(err)
				}
				if attempts.Load() != 2 || time.Since(start) != 0 {
					t.Fatalf("%d attempts in %s, want an immediate retry", attempts.Load(), time.Since(start))
				}
				if state := lastLoginState(t, m); state.Unavailable || !state.NextRetryAfter.IsZero() {
					t.Fatalf("login benched until %s: %v", state.NextRetryAfter, state.LastError)
				}
			})
		})
	}
}

func TestStreamResetTextWithAStatusIsHandledByTheStatus(t *testing.T) {
	for status, want := range map[int]time.Duration{http.StatusBadGateway: 2 * time.Second, http.StatusForbidden: 30 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			m := lastLoginManager(t, scriptedFailoverExecutor{})
			m.MarkResult(t.Context(), Result{AuthID: "only-login", Provider: "codex", Model: lastLoginModel, Error: &Error{HTTPStatus: status, Message: liveStreamReset}})
			if got := time.Until(lastLoginState(t, m).NextRetryAfter); got != want {
				t.Fatalf("status %d cooldown = %s, want %s", status, got, want)
			}
		})
	}
}
