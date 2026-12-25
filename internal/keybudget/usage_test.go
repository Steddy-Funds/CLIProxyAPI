package keybudget

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestDollarsOfEachProvidersOwnUsage(t *testing.T) {
	codex, ok := helps.ParseCodexUsage([]byte(`{"response":{"usage":{"input_tokens":300000,"input_tokens_details":{"cached_tokens":200000},"output_tokens":10000,"output_tokens_details":{"reasoning_tokens":4000},"total_tokens":310000}}}`))
	if !ok {
		t.Fatal("no codex usage")
	}
	claude := helps.ParseClaudeUsage([]byte(`{"usage":{"input_tokens":1000,"cache_read_input_tokens":50000,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":2000},"output_tokens":400,"server_tool_use":{"web_search_requests":2}}}`))
	claudeUSD := (1000*4 + 50000*0.2 + 1000*5 + 2000*8 + 400*20) / 1e6
	gemini := helps.ParseGeminiUsage([]byte(`{"usageMetadata":{"promptTokenCount":10000,"cachedContentTokenCount":4000,"candidatesTokenCount":500,"thoughtsTokenCount":300,"totalTokenCount":10800}}`))
	openai := helps.ParseOpenAIUsage([]byte(`{"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":600},"completion_tokens":200,"completion_tokens_details":{"reasoning_tokens":50},"total_tokens":1200}}`))
	fast := claude
	fast.Speed = "fast"

	for name, test := range map[string]struct {
		record usage.Record
		tokens Tokens
		band   uint8
		usd    float64
	}{
		"claude": {
			usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: claude},
			Tokens{Calls: 1, Uncached: 1000, CacheRead: 50000, CacheWrite5m: 1000, CacheWrite1h: 2000, Output: 400, WebSearches: 2}, 0, claudeUSD + 0.02,
		},
		"claude in fast mode": {
			usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: fast},
			Tokens{Calls: 1, Uncached: 1000, CacheRead: 50000, CacheWrite5m: 1000, CacheWrite1h: 2000, Output: 400, WebSearches: 2}, 0, 2*claudeUSD + 0.02,
		},
		"codex above its price step": {
			usage.Record{Provider: "codex", Model: "gpt-5.5", Detail: codex},
			Tokens{Calls: 1, Uncached: 100000, CacheRead: 200000, Output: 10000}, 3, (100000*10 + 200000*1 + 10000*45) / 1e6,
		},
		"gemini, whose thoughts are output of their own": {
			usage.Record{Provider: "gemini", Model: "vendor/by-hour", Detail: gemini},
			Tokens{Calls: 1, Uncached: 6000, CacheRead: 4000, Output: 800}, 0, (10000*0.1 + 800*0.2) / 1e6,
		},
		"openai compatible, reasoning inside the output": {
			usage.Record{Provider: "openai-compatibility", Model: "gpt-5.5", Detail: openai},
			Tokens{Calls: 1, Uncached: 400, CacheRead: 600, Output: 200}, 0, (400*5 + 600*0.5 + 200*30) / 1e6,
		},
		"a failed attempt pays for the tokens it carries": {
			usage.Record{Provider: "claude", Model: "claude-opus-5-5", Failed: true, Detail: helps.ParseClaudeUsage([]byte(`{"usage":{"input_tokens":1000,"output_tokens":0}}`))},
			Tokens{Calls: 1, Failed: 1, Uncached: 1000}, 0, 0.004,
		},
		"a failed attempt without tokens": {
			usage.Record{Provider: "claude", Model: "claude-opus-5-5", Failed: true},
			Tokens{Calls: 1, Failed: 1}, 0, 0,
		},
		"only a total": {
			usage.Record{Provider: "some-plugin", Model: "claude-opus-5-5", Detail: usage.Detail{TotalTokens: 1000}},
			Tokens{Calls: 1, Unclassified: 1000}, 0, 0.004,
		},
	} {
		t.Run(name, func(t *testing.T) {
			budgets := budgetsFor(t, Deps{}, nil)
			budgets.ledger.SetPrices(testPrices(t, nil))
			budgets.HandleUsage(auth.WithBudgetKey(context.Background(), "swarm"), test.record)
			sum := budgets.ledger.Sum(Filter{Key: "swarm", Provider: test.record.Provider}, testNow)
			if sum.Tokens != test.tokens || !closeTo(sum.USD, test.usd) {
				t.Errorf("got  %+v\nwant %+v, %v dollars", sum, test.tokens, test.usd)
			}
			for _, entry := range budgets.ledger.hours[hourOf(testNow)].lines.rows {
				if entry.of.band != test.band {
					t.Errorf("band %d, want %d", entry.of.band, test.band)
				}
			}
		})
	}
}

func TestEveryAttemptIsBookedOnTheLoginThatServedIt(t *testing.T) {
	budgets := budgetsFor(t, Deps{ProviderOf: func(authID string) string {
		return map[string]string{"kimi-login": "kimi", "claude-login": "claude"}[authID]
	}}, nil)
	ctx, cancel := context.WithCancel(auth.WithBudgetKey(context.Background(), "swarm"))
	cancel()
	detail := usage.Detail{InputTokens: 10, OutputTokens: 1}
	budgets.HandleUsage(ctx, usage.Record{Provider: "claude", AuthID: "claude-login", AuthIndex: "1", Model: "m", Failed: true, Detail: detail})
	budgets.HandleUsage(ctx, usage.Record{Provider: "claude", AuthID: "kimi-login", AuthIndex: "2", Model: "m", Detail: detail})
	budgets.HandleUsage(ctx, usage.Record{Provider: "Some-Plugin", Model: "m", Detail: detail})
	budgets.HandleUsage(ctx, usage.Record{Provider: "gemini", AuthID: "gone", AuthIndex: "3", Model: "m", Detail: detail})
	for _, want := range []Filter{{Provider: "claude", Login: "1"}, {Provider: "kimi", Login: "2"}, {Provider: "some-plugin"}, {Provider: "gemini", Login: "3"}} {
		if sum := budgets.ledger.Sum(want, testNow); sum.Calls != 1 {
			t.Errorf("%+v: %+v", want, sum)
		}
	}
	if sum := budgets.ledger.Sum(Filter{Key: "swarm"}, testNow); sum.Calls != 4 || sum.Tokens.Failed != 1 {
		t.Errorf("%+v", sum)
	}
}

func TestUseWithoutASettledNameTakesTheRecordsKey(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, map[string]string{"key-one": "product"})
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", APIKey: "key-one", Detail: usage.Detail{InputTokens: 1}})
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", APIKey: "key-two", Detail: usage.Detail{InputTokens: 1}})
	for _, key := range []string{"product", OtherKey} {
		if sum := budgets.ledger.Sum(Filter{Key: key}, testNow); sum.Calls != 1 {
			t.Errorf("%s: %+v", key, sum)
		}
	}
	if settled := budgets.Settle("key-one", http.Header{}, nil); settled.Key != "product" {
		t.Errorf("settled %+v", settled)
	}
}
