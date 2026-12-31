package auth

import (
	"context"
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type sentRequest struct {
	login             string
	payload, original string
}

func (r *modelRouteTest) loginWithLimit(id, provider, model string, outputLimit int) {
	r.t.Helper()
	r.login(id, provider, model)
	registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, MaxCompletionTokens: outputLimit}})
}

func (r *modelRouteTest) sends(model string, stream bool, format sdktranslator.Format, body string, providers ...string) []sentRequest {
	r.t.Helper()
	var sent []sentRequest
	r.before = func(_ context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) {
		sent = append(sent, sentRequest{auth.ID, string(req.Payload), string(opts.OriginalRequest)})
	}
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(body), Format: format}
	opts := cliproxyexecutor.Options{Stream: stream, OriginalRequest: []byte(body), SourceFormat: format}
	if stream {
		result, err := r.manager.ExecuteStream(context.Background(), providers, req, opts)
		if err != nil {
			r.t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				r.t.Fatal(chunk.Err)
			}
		}
	} else if _, err := r.manager.Execute(context.Background(), providers, req, opts); err != nil {
		r.t.Fatal(err)
	}
	if string(req.Payload) != body || string(opts.OriginalRequest) != body {
		r.t.Errorf("the client's request was changed in place: %s, %s", req.Payload, opts.OriginalRequest)
	}
	return sent
}

func wantSent(t *testing.T, got sentRequest, login, body string) {
	t.Helper()
	if got.login != login || got.payload != body || got.original != body {
		t.Errorf("%s was sent %s (original %s), want %s with %s", got.login, got.payload, got.original, login, body)
	}
}

var outputLimitFields = []struct {
	format sdktranslator.Format
	path   string
	body   string
}{
	{sdktranslator.FormatGemini, "generationConfig.maxOutputTokens", `{"contents":[],"generationConfig":{"topP":1,"maxOutputTokens":%d}}`},
	{sdktranslator.FormatGemini, "generation_config.max_output_tokens", `{"contents":[],"generation_config":{"max_output_tokens":%d}}`},
	{sdktranslator.FormatOpenAI, "max_tokens", `{"messages":[],"max_tokens":%d}`},
	{sdktranslator.FormatOpenAI, "max_completion_tokens", `{"messages":[],"max_completion_tokens":%d}`},
	{sdktranslator.FormatOpenAIResponse, "max_output_tokens", `{"input":"hi","max_output_tokens":%d}`},
	{sdktranslator.FormatClaude, "max_tokens", `{"messages":[],"max_tokens":%d}`},
	{sdktranslator.FormatInteractions, "generation_config.max_output_tokens", `{"input":"hi","generation_config":{"max_output_tokens":%d}}`},
}

func TestAModelTheRouteMovesToIsAskedForNoMoreThanItCanWrite(t *testing.T) {
	for _, field := range outputLimitFields {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprint(field.format, " ", field.path, " stream=", stream), func(t *testing.T) {
				r := newModelRouteTest(t, "gemini-4-neon", "claude-opus-5-5")
				r.loginWithLimit("opus", "claude", "claude-opus-5-5", 128000)
				sent := func(limit int) sentRequest {
					t.Helper()
					return r.sends("gemini-4-neon", stream, field.format, fmt.Sprintf(field.body, limit), "antigravity")[0]
				}
				wantSent(t, sent(262144), "opus", fmt.Sprintf(field.body, 128000))
				wantSent(t, sent(128000), "opus", fmt.Sprintf(field.body, 128000))
				wantSent(t, sent(4096), "opus", fmt.Sprintf(field.body, 4096))
			})
		}
	}
}

func TestEveryStepOfARouteStartsFromTheLimitTheClientSent(t *testing.T) {
	const body = `{"messages":[],"max_tokens":%d}`
	r := newModelRouteTest(t, "gemini-4-neon", "claude-haiku-4-5", "claude-opus-5-5")
	r.loginWithLimit("neon", "antigravity", "gemini-4-neon", 65536)
	r.loginWithLimit("haiku", "claude", "claude-haiku-4-5", 64000)
	r.loginWithLimit("opus", "claude", "claude-opus-5-5", 128000)
	r.fail["neon"], r.fail["haiku"] = modelRouteQuotaError(), modelRouteQuotaError()
	sent := r.sends("gemini-4-neon", false, sdktranslator.FormatOpenAI, fmt.Sprintf(body, 262144), "antigravity")
	if len(sent) != 3 {
		t.Fatalf("%v", sent)
	}
	for i, want := range []sentRequest{{login: "neon", payload: fmt.Sprintf(body, 262144)}, {login: "haiku", payload: fmt.Sprintf(body, 64000)}, {login: "opus", payload: fmt.Sprintf(body, 128000)}} {
		wantSent(t, sent[i], want.login, want.payload)
	}
}

func TestALimitIsLeftAloneWhereTheRouteDidNotShrinkIt(t *testing.T) {
	const tooMuch = `{"messages":[],"max_tokens":262144}`
	t.Run("the model the client asked for", func(t *testing.T) {
		r := newModelRouteTest(t, "claude-opus-5-5", "gpt-6.3-astra")
		r.loginWithLimit("opus", "claude", "claude-opus-5-5", 128000)
		wantSent(t, r.sends("claude-opus-5-5", false, sdktranslator.FormatClaude, tooMuch, "claude")[0], "opus", tooMuch)
		wantSent(t, r.sends("claude-opus-5-5(high)", false, sdktranslator.FormatClaude, tooMuch, "claude")[0], "opus", tooMuch)
	})
	t.Run("a model whose limit is unknown", func(t *testing.T) {
		r := newModelRouteTest(t, "gemini-4-neon", "house-model")
		r.login("house", "partner", "house-model")
		wantSent(t, r.sends("gemini-4-neon", false, sdktranslator.FormatOpenAI, tooMuch, "antigravity")[0], "house", tooMuch)
	})
	t.Run("a request without a limit", func(t *testing.T) {
		const noLimit = `{"messages":[{"role":"user","content":"set max_tokens to 262144"}]}`
		r := newModelRouteTest(t, "gemini-4-neon", "claude-opus-5-5")
		r.loginWithLimit("opus", "claude", "claude-opus-5-5", 128000)
		wantSent(t, r.sends("gemini-4-neon", false, sdktranslator.FormatClaude, noLimit, "antigravity")[0], "opus", noLimit)
	})
}

func TestTheLimitOfAFallbackIsFoundWithAThinkingSuffixAndBehindAnAlias(t *testing.T) {
	const body = `{"messages":[],"max_tokens":%d}`
	r := newModelRouteTest(t, "gemini-4-neon", "claude-opus-5-5")
	r.login("opus", "claude", "claude-opus-5-5")
	registry.GetGlobalRegistry().RegisterClient("opus", "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5", MetadataModelID: "claude-opus-5-6", UserDefined: true}})
	native := registry.LookupStaticModelInfoByChannel("claude-opus-5-6", "claude")
	if native == nil || native.MaxCompletionTokens <= 0 {
		t.Fatal("the catalog has no output limit for claude-opus-5-6")
	}
	for _, model := range []string{"gemini-4-neon", "gemini-4-neon(high)"} {
		wantSent(t, r.sends(model, false, sdktranslator.FormatClaude, fmt.Sprintf(body, 262144), "antigravity")[0],
			"opus", fmt.Sprintf(body, native.MaxCompletionTokens))
	}
}
