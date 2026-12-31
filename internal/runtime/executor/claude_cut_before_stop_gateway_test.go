package executor

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/http2"
)

func TestClaudeStreamBooksItsFinalUsageOnceWholeOrCutBeforeMessageStop(t *testing.T) {
	const (
		opening = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n"
		final   = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}` + "\n\n"
		stop    = "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	)
	reset := http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	for _, caller := range []struct {
		name    string
		headers http.Header
	}{
		{"with a session id", http.Header{"X-Session-Id": {"session-1"}}},
		{"without a session id", nil},
	} {
		for _, format := range []sdktranslator.Format{sdktranslator.FormatClaude, sdktranslator.FormatOpenAI} {
			for _, cut := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/cut=%t", caller.name, format, cut), func(t *testing.T) {
					helps.ResetClaudeDiagnosticsForTest()
					t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
					upstream := &scriptedStreamBody{chunks: [][]byte{[]byte(opening), []byte(final[:40]), []byte(final[40:])}, finalErr: reset}
					if !cut {
						upstream.chunks, upstream.finalErr = append(upstream.chunks, []byte(stop)), nil
					}
					ledger := usagetest.NewLedger(t)
					ctx, _ := ledger.Context(t)
					auth := directClaudeOAuthAuth()
					auth.ID = ledger.AuthID
					auth.Attributes["base_url"] = "https://api.anthropic.com"
					options := passthroughOptions(format)
					options.Headers = caller.headers
					result, errExecute := NewClaudeExecutor(&config.Config{}).ExecuteStream(scriptedUpstream(ctx, "text/event-stream", upstream), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`),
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
					if cut && (streamErr == nil || streamErr.Error() != reset.Error()) || !cut && streamErr != nil {
						t.Errorf("stream error = %v", streamErr)
					}
					ledger.Expect(t, usagetest.Record{Failed: cut, Input: 10, Output: 5})
					if searches := ledger.Records(t)[0].Detail.WebSearchRequests; searches == nil || *searches != 1 {
						t.Errorf("web searches = %v, want 1", searches)
					}
				})
			}
		}
	}
}
