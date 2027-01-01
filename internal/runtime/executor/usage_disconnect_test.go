package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func logClientBytes(t *testing.T, chunks [][]byte) {
	t.Helper()
	digest := sha256.New()
	for _, chunk := range chunks {
		_, _ = fmt.Fprintf(digest, "%d:", len(chunk))
		_, _ = digest.Write(chunk)
	}
	t.Logf("client-bytes %s chunks=%d sha256=%x", t.Name(), len(chunks), digest.Sum(nil)[:8])
}

type usageStreamExecutor interface {
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

type usageStreamCase struct {
	name          string
	opening, rest string
	afterOpening  usagetest.Record
	model         string
	payload       string
	options       cliproxyexecutor.Options
	setup         func(t *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor)
}

func passthroughOptions(format sdktranslator.Format) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{SourceFormat: format, ResponseFormat: format, Stream: true}
}

func usageStreamCases() []usageStreamCase {
	const (
		codexCreated   = `data: {"type":"response.created","response":{"id":"r1","model":"gpt-5-codex"}}` + "\n\n"
		codexCompleted = `data: {"type":"response.completed","response":{"id":"r1","model":"gpt-5-codex","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}` + "\n\n"
		imageCompleted = `data: {"type":"response.completed","response":{"id":"r1","created_at":1,"output":[{"type":"image_generation_call","output_format":"png","result":"AA=="}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}` + "\n\n"
		geminiOpening  = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}` + "\n\n"
		geminiRest     = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":" there"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}` + "\n\n"
		geminiPayload  = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		stepWithUsage  = `data: {"event_type":"step.delta","delta":{"type":"text","text":"hi"},"usage":{"total_input_tokens":10,"total_output_tokens":2,"total_tokens":12}}` + "\n\n"
		stepsCompleted = `data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5,"total_tokens":15}}}` + "\n\n"
		claudeOpening  = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n"
		claudeRest     = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n" + "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	)
	apiKeyAt := func(newExecutor func() usageStreamExecutor, extra ...string) func(*testing.T, context.Context, string, *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
		return func(_ *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
			auth.Attributes = map[string]string{"api_key": "test-key", "base_url": baseURL}
			for _, flag := range extra {
				auth.Attributes[flag] = "true"
			}
			return ctx, newExecutor()
		}
	}
	codex := func() usageStreamExecutor { return NewCodexExecutor(&config.Config{}) }
	vertex := func() usageStreamExecutor { return NewGeminiVertexExecutor(&config.Config{}) }
	partial := usagetest.Record{Failed: true, Input: 10, Output: 2}

	return []usageStreamCase{
		{
			name: "codex", opening: codexCreated, rest: codexCompleted, afterOpening: usagetest.Record{Failed: true},
			model: "gpt-5-codex", payload: `{"model":"gpt-5-codex","input":"hi","stream":true}`,
			options: passthroughOptions(sdktranslator.FormatOpenAIResponse), setup: apiKeyAt(codex),
		},
		{
			name: "codex image through the responses API", rest: imageCompleted, afterOpening: usagetest.Record{Failed: true},
			opening: `data: {"type":"response.image_generation_call.partial_image","partial_image_index":0,"partial_image_b64":"AA==","output_format":"png"}` + "\n\n",
			model:   "gpt-image-custom", payload: `{"model":"gpt-image-custom","prompt":"a cat","stream":true}`,
			options: codexOpenAIImageTestOptions(codexImagesGenerationsPath, true), setup: apiKeyAt(codex),
		},
		{
			name: "codex image direct", afterOpening: usagetest.Record{Failed: true},
			opening: "event: image_generation.partial_image\n" + `data: {"type":"image_generation.partial_image","b64_json":"AA==","partial_image_index":0}` + "\n\n",
			rest:    "event: image_generation.completed\n" + `data: {"type":"image_generation.completed","b64_json":"AA==","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}` + "\n\n",
			model:   "gpt-image-2", payload: `{"model":"gpt-image-2","prompt":"a cat"}`,
			options: codexOpenAIImageTestOptions(codexImagesGenerationsPath, true), setup: apiKeyAt(codex),
		},
		{
			name: "vertex api key", opening: geminiOpening, rest: geminiRest, afterOpening: partial,
			model: "gemini-3.5-flash", payload: geminiPayload,
			options: passthroughOptions(sdktranslator.FormatGemini), setup: apiKeyAt(vertex),
		},
		{
			name: "vertex service account", opening: geminiOpening, rest: geminiRest, afterOpening: partial,
			model: "gemini-3.5-flash", payload: geminiPayload,
			options: passthroughOptions(sdktranslator.FormatGemini),
			setup: func(t *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
				var serviceAccount map[string]any
				if errUnmarshal := json.Unmarshal(testVertexServiceAccountJSON(t, baseURL+"/token"), &serviceAccount); errUnmarshal != nil {
					t.Fatal(errUnmarshal)
				}
				auth.Metadata = map[string]any{"project_id": "proxy-test", "location": "global", "service_account": serviceAccount}
				target, errParse := url.Parse(baseURL)
				if errParse != nil {
					t.Fatal(errParse)
				}
				transport := http.DefaultTransport.(*http.Transport).Clone()
				transport.Proxy = nil
				t.Cleanup(transport.CloseIdleConnections)
				return context.WithValue(ctx, "cliproxy.roundtripper", issue6258RedirectTransport{target: target, base: transport}), vertex()
			},
		},
		{
			name: "vertex interactions", opening: stepWithUsage, rest: stepsCompleted, afterOpening: partial,
			model: "gemini-3.5-flash", payload: `{"model":"gemini-3.5-flash","input":"hi","stream":true}`,
			options: passthroughOptions(sdktranslator.FormatInteractions), setup: apiKeyAt(vertex, "interactions"),
		},
		{
			name: "gemini interactions", opening: stepWithUsage, rest: stepsCompleted, afterOpening: partial,
			model: "gemini-3.5-flash", payload: `{"model":"gemini-3.5-flash","input":"hi","stream":true}`,
			options: passthroughOptions(sdktranslator.FormatInteractions),
			setup: func(_ *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
				auth.Provider = "gemini-interactions"
				auth.Attributes = map[string]string{"api_key": "test-key", "base_url": baseURL}
				return ctx, NewGeminiInteractionsExecutor(&config.Config{})
			},
		},
		{
			name: "google ultra", opening: stepWithUsage, rest: stepsCompleted, afterOpening: partial,
			model: "gemini-4-hydrogen", payload: `{"model":"gemini-4-hydrogen","input":"hi","stream":true}`,
			options: passthroughOptions(sdktranslator.FormatInteractions),
			setup: func(_ *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
				auth.Provider = constant.GoogleUltra
				auth.Attributes = map[string]string{"base_url": baseURL}
				auth.Metadata = map[string]any{"access_token": "test-token"}
				return ctx, NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
			},
		},
		{
			name: "claude", opening: claudeOpening, rest: claudeRest, afterOpening: partial,
			model: "claude-sonnet-4-6", payload: `{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`,
			options: passthroughOptions(sdktranslator.FormatClaude),
			setup:   apiKeyAt(func() usageStreamExecutor { return NewClaudeExecutor(&config.Config{}) }),
		},
		{
			name: "antigravity", afterOpening: partial,
			opening: `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n",
			rest:    `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":" there"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}` + "\n\n",
			model:   "gemini-4-argon", payload: `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			options: passthroughOptions(sdktranslator.FormatAntigravity),
			setup: func(t *testing.T, ctx context.Context, baseURL string, auth *cliproxyauth.Auth) (context.Context, usageStreamExecutor) {
				installFakeTPUSleeper(t, nil)
				*auth = *newIssue7882Auth(auth.ID, baseURL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				return ctx, NewAntigravityExecutor(&config.Config{})
			},
		},
	}
}

func TestStreamLeavesOneUsageRecordPerAttempt(t *testing.T) {
	const (
		clientLeaves   = "client leaves"
		upstreamBreaks = "upstream breaks off"
		success        = "success"
		upstreamError  = "upstream error"
	)
	for _, tc := range usageStreamCases() {
		for _, ending := range []string{clientLeaves, upstreamBreaks, success, upstreamError} {
			t.Run(tc.name+"/"+ending, func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if r.URL.Path == "/token" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
						return
					}
					attempts.Add(1)
					if ending == upstreamError {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"error":{"code":500,"message":"boom","status":"INTERNAL"}}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, tc.opening)
					_ = http.NewResponseController(w).Flush()
					switch ending {
					case success:
						_, _ = io.WriteString(w, tc.rest)
					case upstreamBreaks:
						panic(http.ErrAbortHandler)
					case clientLeaves:
						<-r.Context().Done()
					}
				}))
				defer server.Close()

				ledger := usagetest.NewLedger(t)
				ctx, disconnect := ledger.Context(t)
				auth := &cliproxyauth.Auth{ID: ledger.AuthID}
				ctx, exec := tc.setup(t, ctx, server.URL, auth)
				result, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}, tc.options)

				var received [][]byte
				var streamErr error
				if errExecute == nil {
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							streamErr = chunk.Err
							continue
						}
						received = append(received, chunk.Payload)
						if ending == clientLeaves {
							disconnect()
						}
					}
				}

				switch ending {
				case clientLeaves:
					if errExecute != nil || len(received) == 0 {
						t.Fatalf("stream did not start: %v", errExecute)
					}
					ledger.Expect(t, tc.afterOpening)
				case upstreamBreaks:
					if errExecute != nil || streamErr == nil {
						t.Fatalf("errors = %v, %v; want a stream error", errExecute, streamErr)
					}
					logClientBytes(t, received)
					ledger.Expect(t, tc.afterOpening)
				case success:
					if errExecute != nil || streamErr != nil {
						t.Fatalf("errors = %v, %v; want none", errExecute, streamErr)
					}
					logClientBytes(t, received)
					ledger.Expect(t, usagetest.Record{Input: 10, Output: 5})
				case upstreamError:
					if errExecute == nil && streamErr == nil {
						t.Fatal("upstream error was not reported")
					}
					want := make([]usagetest.Record, attempts.Load())
					for i := range want {
						want[i].Failed = true
					}
					ledger.Expect(t, want...)
				}
			})
		}
	}
}

func scriptedUpstream(ctx context.Context, contentType string, bodies ...io.ReadCloser) context.Context {
	var next atomic.Int32
	return context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := int(next.Add(1))
		if n > len(bodies) {
			return nil, errors.New("unexpected extra upstream request")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: bodies[n-1], Request: r}, nil
	})))
}

func TestClaudeNonStreamCutOffKeepsReportedUsage(t *testing.T) {
	const opening = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n"
	for _, tc := range []struct {
		name, received string
		output         int64
	}{
		{"opening", opening, 2},
		{"final usage over two data lines", opening + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},` + "\n" + `data: "usage":{"output_tokens":5}}` + "\n\n", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := usagetest.NewLedger(t)
			ctx, disconnect := ledger.Context(t)
			ctx = scriptedUpstream(ctx, "text/event-stream", &scriptedStreamBody{
				chunks:      [][]byte{[]byte(tc.received)},
				onFinalRead: disconnect,
				finalErr:    context.Canceled,
			})
			auth := &cliproxyauth.Auth{ID: ledger.AuthID, Attributes: map[string]string{"api_key": "test-key", "base_url": "https://example.invalid"}}
			_, errExecute := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI})
			if !errors.Is(errExecute, context.Canceled) {
				t.Fatalf("Execute() error = %v, want canceled", errExecute)
			}
			ledger.Expect(t, usagetest.Record{Failed: true, Input: 10, Output: tc.output})
		})
	}
}

func TestClaudeNonStreamSuccessWithoutUsageLeavesOneRecord(t *testing.T) {
	ledger := usagetest.NewLedger(t)
	ctx, _ := ledger.Context(t)
	ctx = scriptedUpstream(ctx, "text/event-stream", &scriptedStreamBody{chunks: [][]byte{[]byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[]}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		`data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n")}})
	auth := &cliproxyauth.Auth{ID: ledger.AuthID, Attributes: map[string]string{"api_key": "test-key", "base_url": "https://example.invalid"}}
	_, errExecute := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI})
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	ledger.Expect(t, usagetest.Record{})
}

type expiringContext struct {
	context.Context
	done    chan struct{}
	expired atomic.Bool
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *expiringContext) expire() {
	if c.expired.CompareAndSwap(false, true) {
		close(c.done)
	}
}

func TestClaudeStreamDeadlineWithoutUsageLeavesFailedRecord(t *testing.T) {
	for name, readEnd := range map[string]error{"read fails": context.DeadlineExceeded, "upstream ends cleanly": io.EOF} {
		t.Run(name, func(t *testing.T) {
			ledger := usagetest.NewLedger(t)
			parent, _ := ledger.Context(t)
			deadline := &expiringContext{Context: parent, done: make(chan struct{})}
			ctx := scriptedUpstream(deadline, "text/event-stream", &scriptedStreamBody{
				chunks:      [][]byte{[]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")},
				onFinalRead: deadline.expire,
				finalErr:    readEnd,
			})
			auth := &cliproxyauth.Auth{ID: ledger.AuthID, Attributes: map[string]string{"api_key": "test-key", "base_url": "https://example.invalid"}}
			result, errExecute := NewClaudeExecutor(&config.Config{}).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`),
			}, passthroughOptions(sdktranslator.FormatClaude))
			if errExecute != nil {
				t.Fatal(errExecute)
			}
			for range result.Chunks {
			}
			ledger.Expect(t, usagetest.Record{Failed: true})
		})
	}
}

type closeNotifyingBody struct {
	io.ReadCloser
	closed    chan struct{}
	closeOnce sync.Once
}

func (b *closeNotifyingBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.ReadCloser.Close()
}

func TestClientLeavingWhileAChunkWaitsLeavesOneUsageRecord(t *testing.T) {
	blockedSendPaths := map[string]bool{"codex": true, "codex image through the responses API": true, "codex image direct": true}
	for _, tc := range usageStreamCases() {
		if !blockedSendPaths[tc.name] {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			ledger := usagetest.NewLedger(t)
			ctx, disconnect := ledger.Context(t)
			auth := &cliproxyauth.Auth{ID: ledger.AuthID}
			ctx, exec := tc.setup(t, ctx, "https://example.invalid", auth)
			upstream := &closeNotifyingBody{closed: make(chan struct{}), ReadCloser: &scriptedStreamBody{
				chunks: [][]byte{[]byte(tc.opening), []byte(tc.opening)},
			}}
			result, errExecute := exec.ExecuteStream(scriptedUpstream(ctx, "text/event-stream", upstream), auth, cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}, tc.options)
			if errExecute != nil {
				t.Fatal(errExecute)
			}
			if first := <-result.Chunks; first.Err != nil {
				t.Fatal(first.Err)
			}
			disconnect()
			<-upstream.closed
			for range result.Chunks {
			}
			ledger.Expect(t, tc.afterOpening)
		})
	}
}

func TestCodexExecuteLeavesOneUsageRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		want  usagetest.Record
	}{
		{"success with usage", `{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, usagetest.Record{Input: 10, Output: 5}},
		{"success without usage", `{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}}`, usagetest.Record{}},
		{"failure with usage", `{"type":"response.failed","response":{"id":"r1","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, usagetest.Record{Failed: true, Input: 10, Output: 5}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ledger := usagetest.NewLedger(t)
				ctx, _ := ledger.Context(t)
				ctx = scriptedUpstream(ctx, "text/event-stream", &scriptedStreamBody{chunks: [][]byte{[]byte("data: " + tc.event + "\n\n")}})
				auth := &cliproxyauth.Auth{ID: ledger.AuthID, Attributes: map[string]string{"api_key": "test-key", "base_url": "https://example.invalid"}}
				req := cliproxyexecutor.Request{Model: "gpt-5-codex", Payload: []byte(`{"model":"gpt-5-codex","input":"hi"}`)}
				opts := passthroughOptions(sdktranslator.FormatOpenAIResponse)
				opts.Stream = stream
				exec := NewCodexExecutor(&config.Config{})
				if stream {
					result, errExecute := exec.ExecuteStream(ctx, auth, req, opts)
					if errExecute == nil {
						for range result.Chunks {
						}
					}
				} else if _, errExecute := exec.Execute(ctx, auth, req, opts); (errExecute != nil) != tc.want.Failed {
					t.Fatalf("Execute() error = %v, want failure = %t", errExecute, tc.want.Failed)
				}
				ledger.Expect(t, tc.want)
			})
		}
	}
}

func TestAntigravityClaudeExecuteFailureKeepsReportedUsage(t *testing.T) {
	installFakeTPUSleeper(t, nil)
	const opening = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
	const continues = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"CONTINUATION","continuationToken":"next"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
	const secondLeg = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":" there"}]}}],"usageMetadata":{"candidatesTokenCount":3,"totalTokenCount":3}}}` + "\n\n"
	const finished = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}` + "\n\n"
	broken := errors.New("connection reset")
	for _, tc := range []struct {
		name   string
		bodies func(disconnect func()) []io.ReadCloser
		want   []usagetest.Record
	}{
		{"client leaves", func(disconnect func()) []io.ReadCloser {
			return []io.ReadCloser{&scriptedStreamBody{chunks: [][]byte{[]byte(opening)}, onFinalRead: disconnect, finalErr: context.Canceled}}
		}, []usagetest.Record{{Failed: true, Input: 10, Output: 2}}},
		{"upstream breaks off", func(func()) []io.ReadCloser {
			return []io.ReadCloser{&scriptedStreamBody{chunks: [][]byte{[]byte(opening)}, finalErr: broken}}
		}, []usagetest.Record{{Failed: true, Input: 10, Output: 2}}},
		{"second leg breaks off", func(func()) []io.ReadCloser {
			return []io.ReadCloser{
				&scriptedStreamBody{chunks: [][]byte{[]byte(continues)}},
				&scriptedStreamBody{chunks: [][]byte{[]byte(secondLeg)}, finalErr: broken},
			}
		}, []usagetest.Record{{Failed: true, Input: 10, Output: 5}}},
		{"success", func(func()) []io.ReadCloser {
			return []io.ReadCloser{&scriptedStreamBody{chunks: [][]byte{[]byte(finished)}}}
		}, []usagetest.Record{{Input: 10, Output: 5}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := usagetest.NewLedger(t)
			ctx, disconnect := ledger.Context(t)
			ctx = scriptedUpstream(ctx, "text/event-stream", tc.bodies(disconnect)...)
			auth := newIssue7882Auth(ledger.AuthID, "https://example.invalid")
			_, errExecute := NewAntigravityExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude})
			if (errExecute != nil) != tc.want[0].Failed {
				t.Fatalf("Execute() error = %v, want failure = %t", errExecute, tc.want[0].Failed)
			}
			ledger.Expect(t, tc.want...)
		})
	}
}

func TestAntigravityRetryEndingInExhaustedBudgetKeepsTheRetriedUsage(t *testing.T) {
	installFakeTPUSleeper(t, nil)
	const continues = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"CONTINUATION","continuationToken":"next"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
	const retriedLeg = `data: {"response":{"usageMetadata":{"candidatesTokenCount":3,"totalTokenCount":3}}}` + "\n\n"
	responses := []*http.Response{
		{StatusCode: http.StatusOK, Body: &scriptedStreamBody{chunks: [][]byte{[]byte(continues)}}},
		{StatusCode: http.StatusOK, Body: &scriptedStreamBody{chunks: [][]byte{[]byte(retriedLeg)}, finalErr: errors.New("incomplete envelope: unexpected EOF")}},
		{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens budget has already been exhausted for this continuation"}}`))},
	}
	ledger := usagetest.NewLedger(t)
	ctx, _ := ledger.Context(t)
	var next atomic.Int32
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		n := int(next.Add(1))
		if n > len(responses) {
			return nil, errors.New("unexpected extra upstream request")
		}
		response := responses[n-1]
		response.Request = r
		response.Header = http.Header{"Content-Type": {"text/event-stream"}}
		return response, nil
	})))
	_, errExecute := NewAntigravityExecutor(&config.Config{}).Execute(ctx, newIssue7882Auth(ledger.AuthID, "https://example.invalid"), cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude})
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	ledger.Expect(t, usagetest.Record{Failed: true, Output: 3}, usagetest.Record{Input: 10, Output: 2})
}

func TestAntigravityInternalRetryRecordsBothAttempts(t *testing.T) {
	const usageOnly = `data: {"response":{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
	const finished = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}` + "\n\n"
	retryable := errors.New("incomplete envelope: unexpected EOF")
	for _, stream := range []bool{false, true} {
		for _, reported := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/reported=%t", stream, reported), func(t *testing.T) {
				installFakeTPUSleeper(t, nil)
				ledger := usagetest.NewLedger(t)
				ctx, _ := ledger.Context(t)
				first := &scriptedStreamBody{finalErr: retryable}
				want := []usagetest.Record{{Input: 10, Output: 5}}
				if reported {
					first.chunks = [][]byte{[]byte(usageOnly)}
					want = []usagetest.Record{{Failed: true, Input: 10, Output: 2}, {Input: 10, Output: 5}}
				}
				ctx = scriptedUpstream(ctx, "text/event-stream", first, &scriptedStreamBody{chunks: [][]byte{[]byte(finished)}})
				auth := newIssue7882Auth(ledger.AuthID, "https://example.invalid")
				req := cliproxyexecutor.Request{
					Model:   "claude-sonnet-4-6",
					Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`),
				}
				opts := passthroughOptions(sdktranslator.FormatClaude)
				opts.Stream = stream
				exec := NewAntigravityExecutor(&config.Config{})
				if stream {
					result, errExecute := exec.ExecuteStream(ctx, auth, req, opts)
					if errExecute != nil {
						t.Fatal(errExecute)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
					t.Fatal(errExecute)
				}
				ledger.Expect(t, want...)
				if records := ledger.Records(t); len(records) == 2 && records[0].RequestID == records[1].RequestID {
					t.Errorf("both attempts share the request ID %q", records[0].RequestID)
				}
			})
		}
	}
}

func websocketUpstream(t *testing.T, serve func(conn *websocket.Conn)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		serve(conn)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestWebsocketStreamLeavesOneUsageRecord(t *testing.T) {
	const (
		delta     = `{"type":"response.output_text.delta","delta":"hi"}`
		completed = `{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`
		failed    = `{"type":"response.failed","response":{"id":"r1","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`
	)
	providers := []struct {
		name string
		exec func() usageStreamExecutor
		auth func(auth *cliproxyauth.Auth, baseURL string)
		req  cliproxyexecutor.Request
	}{
		{
			"codex", func() usageStreamExecutor { return NewCodexWebsocketsExecutor(&config.Config{}) },
			func(auth *cliproxyauth.Auth, baseURL string) {
				auth.Attributes = map[string]string{"api_key": "test-key", "base_url": baseURL}
			},
			cliproxyexecutor.Request{Model: "gpt-5-codex", Payload: []byte(`{"model":"gpt-5-codex","input":[{"type":"message","role":"user","content":"hi"}]}`)},
		},
		{
			"xai", func() usageStreamExecutor { return NewXAIWebsocketsExecutor(&config.Config{}) },
			func(auth *cliproxyauth.Auth, baseURL string) {
				auth.Provider = "xai"
				auth.Attributes = map[string]string{"base_url": baseURL, "websockets": "true"}
				auth.Metadata = map[string]any{"access_token": "test-token"}
			},
			cliproxyexecutor.Request{Model: "grok-4.3", Payload: []byte(`{"model":"grok-4.3","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)},
		},
	}
	endings := []struct {
		name   string
		frames []string
		leaves bool
		want   usagetest.Record
	}{
		{"client leaves", []string{delta}, true, usagetest.Record{Failed: true}},
		{"upstream breaks off", []string{delta}, false, usagetest.Record{Failed: true}},
		{"upstream error", []string{delta, failed}, false, usagetest.Record{Failed: true, Input: 10, Output: 5}},
		{"success", []string{delta, completed}, false, usagetest.Record{Input: 10, Output: 5}},
	}
	for _, provider := range providers {
		for _, ending := range endings {
			t.Run(provider.name+"/"+ending.name, func(t *testing.T) {
				server := websocketUpstream(t, func(conn *websocket.Conn) {
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						t.Errorf("read request: %v", errRead)
						return
					}
					for _, frame := range ending.frames {
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
							t.Errorf("write frame: %v", errWrite)
						}
					}
					if ending.leaves {
						_, _, _ = conn.ReadMessage()
					}
				})
				ledger := usagetest.NewLedger(t)
				ctx, disconnect := ledger.Context(t)
				auth := &cliproxyauth.Auth{ID: ledger.AuthID}
				provider.auth(auth, server.URL)
				opts := passthroughOptions(sdktranslator.FormatOpenAIResponse)
				opts.Metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()}
				result, errExecute := provider.exec().ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(ctx), auth, provider.req, opts)
				if errExecute != nil {
					t.Fatal(errExecute)
				}
				var received [][]byte
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						continue
					}
					received = append(received, chunk.Payload)
					if ending.leaves {
						disconnect()
					}
				}
				if !ending.leaves {
					logClientBytes(t, received)
				}
				ledger.Expect(t, ending.want)
			})
		}
	}
}

type terminalResponseHook struct{ onTerminal func() }

func (h terminalResponseHook) Levels() []log.Level { return []log.Level{log.InfoLevel} }

func (h terminalResponseHook) Fire(entry *log.Entry) error {
	if strings.Contains(entry.Message, "upstream terminal response") {
		h.onTerminal()
	}
	return nil
}

func TestXAIWebsocketClientLeavingAfterCompletionKeepsTheSuccess(t *testing.T) {
	server := websocketUpstream(t, func(conn *websocket.Conn) {
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read request: %v", errRead)
			return
		}
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r1","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`)); errWrite != nil {
			t.Errorf("write frame: %v", errWrite)
		}
		_, _, _ = conn.ReadMessage()
	})
	ledger := usagetest.NewLedger(t)
	ctx, disconnect := ledger.Context(t)
	logger := log.StandardLogger()
	previousLevel := logger.GetLevel()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() {
		logger.SetLevel(previousLevel)
		logger.ReplaceHooks(previousHooks)
	})
	logger.SetLevel(log.InfoLevel)
	left := make(chan struct{})
	logger.AddHook(terminalResponseHook{onTerminal: func() {
		disconnect()
		close(left)
	}})

	auth := &cliproxyauth.Auth{ID: ledger.AuthID, Provider: "xai", Attributes: map[string]string{"base_url": server.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "test-token"}}
	opts := passthroughOptions(sdktranslator.FormatOpenAIResponse)
	opts.Metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()}
	result, errExecute := NewXAIWebsocketsExecutor(&config.Config{}).ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(ctx), auth, cliproxyexecutor.Request{
		Model: "grok-4.3", Payload: []byte(`{"model":"grok-4.3","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`),
	}, opts)
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	<-left
	for range result.Chunks {
	}
	ledger.Expect(t, usagetest.Record{Input: 10, Output: 5})
}

func TestCodexDuplexDisconnectLeavesOneRecordPerCreate(t *testing.T) {
	const (
		created1   = `{"type":"response.created","response":{"id":"r1","output":[]}}`
		completed1 = `{"type":"response.completed","response":{"id":"r1","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":0},"input_tokens_details":{"cached_tokens":0}}}}`
		created2   = `{"type":"response.created","response":{"id":"r2","output":[]}}`
		completed2 = `{"type":"response.completed","response":{"id":"r2","output":[],"usage":{"input_tokens":20,"output_tokens":7,"total_tokens":27,"output_tokens_details":{"reasoning_tokens":0},"input_tokens_details":{"cached_tokens":0}}}}`
		create2    = `{"type":"response.create","model":"gpt-6-astra","previous_response_id":"r1","input":[{"role":"user","content":"again"}]}`
	)
	first := usagetest.Record{Input: 10, Output: 5}
	for _, tc := range []struct {
		name    string
		answers [][]string
		want    []usagetest.Record
	}{
		{"during the first response", [][]string{{created1}}, []usagetest.Record{{Failed: true}}},
		{"after the first response", [][]string{{created1, completed1}}, []usagetest.Record{first}},
		{"second create not yet answered", [][]string{{created1, completed1}, {}}, []usagetest.Record{first, {Failed: true}}},
		{"during the second response", [][]string{{created1, completed1}, {created2}}, []usagetest.Record{first, {Failed: true}}},
		{"after the second response", [][]string{{created1, completed1}, {created2, completed2}}, []usagetest.Record{first, {Input: 20, Output: 7}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := usagetest.NewLedger(t)
			ctx, disconnect := ledger.Context(t)
			server := websocketUpstream(t, func(conn *websocket.Conn) {
				for _, answer := range tc.answers {
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						t.Errorf("read create: %v", errRead)
						return
					}
					if len(answer) == 0 {
						disconnect()
					}
					for _, frame := range answer {
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
							t.Errorf("write frame: %v", errWrite)
						}
					}
				}
				_, _, _ = conn.ReadMessage()
			})
			input := make(chan cliproxyexecutor.WebsocketInput, 1)
			ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			auth := &cliproxyauth.Auth{ID: ledger.AuthID, Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
			result, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","input":[]}`)}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString("codex"),
				Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
			})
			if errExecute != nil {
				t.Fatal(errExecute)
			}
			var frames []string
			for _, answer := range tc.answers {
				frames = append(frames, answer...)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil || len(frames) == 0 {
					continue
				}
				if strings.TrimSpace(string(chunk.Payload)) != frames[0] {
					t.Errorf("client got %s, want %s", chunk.Payload, frames[0])
				}
				frames = frames[1:]
				if len(frames) == 0 && len(tc.answers[len(tc.answers)-1]) > 0 {
					disconnect()
				} else if ojson.GetBytes(chunk.Payload, "response.id").String() == "r1" && ojson.GetBytes(chunk.Payload, "type").String() == "response.completed" {
					input <- cliproxyexecutor.WebsocketInput{Payload: []byte(create2)}
				}
			}
			ledger.Expect(t, tc.want...)
		})
	}
}
