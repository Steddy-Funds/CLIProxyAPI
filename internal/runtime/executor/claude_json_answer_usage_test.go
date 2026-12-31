package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeStreamAnsweredInJSONBooksItsUsage(t *testing.T) {
	const oneLine = `{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":7,"cache_creation_input_tokens":3,"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}`
	overLines := strings.NewReplacer(`,"`, ",\n  \"", `:{`, ": {\n  ").Replace(oneLine)
	for _, answer := range []struct{ name, body string }{
		{"on one line", oneLine + "\n"},
		{"over several lines", overLines + "\n"},
		{"over several lines without a last newline", overLines},
		{"with blank lines", strings.ReplaceAll(overLines, "\n", "\n\n") + "\n"},
	} {
		for _, format := range []sdktranslator.Format{sdktranslator.FormatClaude, sdktranslator.FormatOpenAI} {
			t.Run(format.String()+"/"+answer.name, func(t *testing.T) {
				helps.ResetClaudeDiagnosticsForTest()
				t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
				ledger := usagetest.NewLedger(t)
				ctx, _ := ledger.Context(t)
				ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer.body)), Request: r}, nil
				})))
				auth := directClaudeOAuthAuth()
				auth.ID = ledger.AuthID
				auth.Attributes["base_url"] = "https://api.anthropic.com"
				result, errExecute := NewClaudeExecutor(&config.Config{}).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
					Model:   "claude-sonnet-4-6",
					Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`),
				}, passthroughOptions(format))
				if errExecute != nil {
					t.Fatal(errExecute)
				}
				for range result.Chunks {
				}
				booked := ledger.Records(t)
				if len(booked) != 1 {
					t.Fatalf("%d usage records, want 1", len(booked))
				}
				got := booked[0].Detail
				if got.InputTokens != 10 || got.OutputTokens != 5 || got.CacheReadTokens != 7 || got.CacheCreationTokens != 3 {
					t.Errorf("booked input %d, output %d, cache read %d and created %d, want 10, 5, 7 and 3", got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheCreationTokens)
				}
				if got.WebSearchRequests == nil || *got.WebSearchRequests != 1 {
					t.Errorf("web searches = %v, want 1", got.WebSearchRequests)
				}
			})
		}
	}
}
