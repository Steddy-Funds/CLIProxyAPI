package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityContinuationWaitsAsLongAsAGeneric404Names(t *testing.T) {
	const (
		unfinished = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first "}]},"finishReason":"CONTINUATION","continuationToken":"token-2"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
		finished   = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"second"}]},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":3,"totalTokenCount":3}}}` + "\n\n"
	)
	beside := func(seconds string) string {
		return strings.Replace(antigravitySiblingRetryInfo600s404, "600s", seconds, 1)
	}
	for _, refusal := range []struct {
		name, body string
		wait       time.Duration
	}{
		{"beside the error", beside("30s"), 30 * time.Second},
		{"in the error", strings.Replace(antigravityRetryInfo90s404Body, "90s", "30s", 1), 30 * time.Second},
		{"in the error and longer beside it", strings.Replace(antigravityRetryInfo0sThen90s404, "90s", "30s", 1), 30 * time.Second},
		{"nowhere", antigravityGenericNotFoundBody, 0},
	} {
		for _, inBand := range []bool{false, true} {
			name := refusal.name + "/as a status"
			if inBand {
				name = refusal.name + "/in the stream"
			}
			t.Run(name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					call := calls.Add(1)
					if call == 2 && !inBand {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, refusal.body)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					switch call {
					case 1:
						_, _ = io.WriteString(w, unfinished)
					case 2:
						_, _ = io.WriteString(w, "data: "+refusal.body+"\n\n")
					default:
						_, _ = io.WriteString(w, finished)
					}
				}))
				defer upstream.Close()
				auth := newIssue7882Auth("login-"+t.Name(), upstream.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				result, errExecute := NewAntigravityExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-3.7-flash",
					Payload: []byte(`{"model":"gemini-3.7-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI, Stream: true})
				if errExecute != nil {
					t.Fatal(errExecute)
				}
				var answer strings.Builder
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream error = %v", chunk.Err)
					}
					answer.Write(chunk.Payload)
				}
				if calls.Load() != 3 || !strings.Contains(answer.String(), "second") {
					t.Fatalf("%d upstream calls, want 3 and the whole answer: %s", calls.Load(), answer.String())
				}
				if len(*sleeps) != 1 {
					t.Fatalf("waits = %v, want one", *sleeps)
				}
				waited := (*sleeps)[0]
				if refusal.wait > 0 && waited != refusal.wait || refusal.wait == 0 && waited > 100*time.Millisecond {
					t.Errorf("waited %s, want %s", waited, refusal.wait)
				}
			})
		}
	}
}
