package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/http2"
)

func TestClaudeStreamBooksItsFinalUsageOnceWholeOrCutBeforeMessageStop(t *testing.T) {
	const (
		opening = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":7,"cache_creation_input_tokens":3,"output_tokens":2}}}` + "\n\n"
		final   = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}` + "\n\n"
		split   = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},` + "\n" + `data: "usage":{"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}` + "\n\n"
		stop    = "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	)
	reset := http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	arrivals := []struct {
		name          string
		cut           bool
		resetWithData bool
		content       []string
	}{
		{"whole", false, false, []string{opening, final[:40], final[40:], stop}},
		{"whole in one read", false, false, []string{opening + final + stop}},
		{"cut", true, false, []string{opening, final[:40], final[40:]}},
		{"cut after one read", true, false, []string{opening + final}},
		{"cut before the last newline", true, false, []string{opening, strings.TrimRight(final, "\n")}},
		{"cut before the last newline after one read", true, false, []string{opening + strings.TrimRight(final, "\n")}},
		{"cut by the read that brings the opening and the final usage", true, true, []string{opening + final}},
		{"cut before the last newline by the read that brings the opening and the final usage", true, true, []string{opening + strings.TrimRight(final, "\n")}},
		{"whole with the final usage over two data lines", false, false, []string{opening, split, stop}},
		{"cut after a final usage over two data lines", true, false, []string{opening, split}},
		{"cut before the last newline of a final usage over two data lines", true, false, []string{opening, strings.TrimRight(split, "\n")}},
		{"cut by the read that brings the opening and a final usage over two data lines", true, true, []string{opening + split}},
	}
	for _, caller := range []struct {
		name    string
		headers http.Header
		thread  string
	}{
		{"with a session id", http.Header{"X-Session-Id": {"session-1"}}, ""},
		{"without a session id", nil, ""},
		{"in a thread", nil, `"thread":{"type":"create"},`},
		{"in a thread with a session id", http.Header{"X-Session-Id": {"session-1"}}, `"thread":{"type":"create"},`},
	} {
		for _, format := range []sdktranslator.Format{sdktranslator.FormatClaude, sdktranslator.FormatOpenAI} {
			for _, arrival := range arrivals {
				t.Run(fmt.Sprintf("%s/%s/%s", caller.name, format, arrival.name), func(t *testing.T) {
					helps.ResetClaudeDiagnosticsForTest()
					t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
					upstream := &scriptedStreamBody{}
					for _, content := range arrival.content {
						upstream.chunks = append(upstream.chunks, []byte(content))
					}
					if arrival.cut {
						upstream.finalErr = reset
					}
					var body io.ReadCloser = upstream
					if arrival.resetWithData {
						body = io.NopCloser(iotest.DataErrReader(upstream))
					}
					ledger := usagetest.NewLedger(t)
					ctx, _ := ledger.Context(t)
					ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
						unbuffered := http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": {"identity"}}
						return &http.Response{StatusCode: http.StatusOK, Header: unbuffered, Body: body, Request: r}, nil
					})))
					auth := directClaudeOAuthAuth()
					auth.ID = ledger.AuthID
					auth.Attributes["base_url"] = "https://api.anthropic.com"
					options := passthroughOptions(format)
					options.Headers = caller.headers
					result, errExecute := NewClaudeExecutor(&config.Config{}).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6",` + caller.thread + `"max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`),
					}, options)
					if errExecute != nil {
						t.Fatal(errExecute)
					}
					var streamErr error
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							streamErr = chunk.Err
						}
					}
					if arrival.cut && (streamErr == nil || streamErr.Error() != reset.Error()) || !arrival.cut && streamErr != nil {
						t.Errorf("stream error = %v", streamErr)
					}
					ledger.Expect(t, usagetest.Record{Failed: arrival.cut, Input: 10, Output: 5})
					booked := ledger.Records(t)[0].Detail
					if booked.CacheReadTokens != 7 || booked.CacheCreationTokens != 3 {
						t.Errorf("cache read = %d and created = %d, want 7 and 3", booked.CacheReadTokens, booked.CacheCreationTokens)
					}
					if searches := booked.WebSearchRequests; searches == nil || *searches != 1 {
						t.Errorf("web searches = %v, want 1", searches)
					}
				})
			}
		}
	}
}
